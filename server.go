package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/richardartoul/gobuildcache/pkg/backends"
	"github.com/richardartoul/gobuildcache/pkg/locking"
	"github.com/richardartoul/gobuildcache/pkg/metrics"

	"github.com/pierrec/lz4/v4"
)

const (
	// Bump this string whenever you make backwards-incompatible changes to the file format.
	fileFormatVersion = "v2"
)

// Cmd represents a cache command type.
type Cmd string

const (
	CmdPut   = Cmd("put")
	CmdGet   = Cmd("get")
	CmdClose = Cmd("close")
)

// Request represents a request from the go command.
type Request struct {
	ID       int64
	Command  Cmd
	ActionID []byte `json:",omitempty"`
	OutputID []byte `json:",omitempty"`
	Body     io.Reader
	BodySize int64 `json:",omitempty"`
}

// Response represents a response to the go command.
type Response struct {
	ID            int64      `json:",omitempty"`
	Err           string     `json:",omitempty"`
	KnownCommands []Cmd      `json:",omitempty"`
	Miss          bool       `json:",omitempty"`
	OutputID      []byte     `json:",omitempty"`
	Size          int64      `json:",omitempty"`
	Time          *time.Time `json:",omitempty"`
	DiskPath      string     `json:",omitempty"`
}

// CacheProg implements the GOCACHEPROG protocol.
// It manages a local disk cache that Go build tools access directly,
// and uses a backend for distributed/persistent storage.
type CacheProg struct {
	backend    backends.Backend
	localCache *localCache
	reader     *bufio.Reader
	writer     struct {
		sync.Mutex
		w *bufio.Writer
	}

	debug           bool
	printStats      bool
	compression     bool
	readOnly        bool
	backendFallback bool
	statsDir        string
	logger          *slog.Logger
	startTime       time.Time

	// Latency tracking using DDSketch for quantile estimation.
	latencyTracker *metrics.LatencyTracker

	// both GET and PUT requests are modifying the filesystem to cache
	// files (GET loading from the backend and PUT writing directly), so
	// we take a lock per action ID to avoid duplicating that work, such as
	// fetching the same entry from the backend several times. Local cache
	// writes are atomic and isolated, so the lock is not needed for
	// correctness and requests proceed without it if it can't be acquired.
	//
	// We have multiple implementations of locker, one of which uses the
	// filesystem itself to do the locking so it works even if there are
	// multiple instances of the cache program running concurrently using
	// the same cache directory.
	locker locking.Group

	// Stats.
	seenActionIDs struct {
		sync.Mutex
		ids map[string]int // Maps action ID to request count
	}
	duplicateGets         atomic.Int64
	duplicatePuts         atomic.Int64
	putCount              atomic.Int64
	skippedPuts           atomic.Int64
	getCount              atomic.Int64
	hitCount              atomic.Int64
	localCacheHits        atomic.Int64
	backendCacheHits      atomic.Int64
	deduplicatedGets      atomic.Int64
	deduplicatedPuts      atomic.Int64
	retriedRequests       atomic.Int64
	totalRetries          atomic.Int64
	unlockedRequests      atomic.Int64 // Requests that ran without the lock because it couldn't be acquired
	backendBytesRead      atomic.Int64 // Total bytes read from backend
	backendBytesWritten   atomic.Int64 // Total bytes written to backend
	compressionBytesIn    atomic.Int64 // Uncompressed bytes before compression
	compressionBytesOut   atomic.Int64 // Compressed bytes after compression
	decompressionBytesIn  atomic.Int64 // Compressed bytes before decompression
	decompressionBytesOut atomic.Int64 // Uncompressed bytes after decompression
	failedGets            atomic.Int64 // handleGet returned an error
	failedPuts            atomic.Int64 // handlePut returned an error
	failedBackendPuts     atomic.Int64 // Synchronous backend PUT failed after the local cache write succeeded
}

// NewCacheProg creates a new cache program instance.
// cacheDir is the local directory where cached files are stored for Go build tools to access.
func NewCacheProg(
	backend backends.Backend,
	sfGroup locking.Group,
	cacheDir string,
	debug bool,
	printStats bool,
	compression bool,
	readOnly bool,
	statsDir string,
	backendFallback bool,
) (*CacheProg, error) {
	logLevel := slog.LevelInfo
	if debug {
		logLevel = slog.LevelDebug
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: logLevel,
	}))

	localCache, err := newLocalCache(cacheDir, logger)
	if err != nil {
		return nil, err
	}

	cp := &CacheProg{
		backend:         backend,
		localCache:      localCache,
		reader:          bufio.NewReader(os.Stdin),
		debug:           debug,
		printStats:      printStats,
		compression:     compression,
		readOnly:        readOnly,
		backendFallback: backendFallback,
		statsDir:        statsDir,
		logger:          logger,
		startTime:       time.Now(),
		locker:          sfGroup,
		latencyTracker:  metrics.NewLatencyTracker(0.01), // 1% relative accuracy
	}
	cp.writer.w = bufio.NewWriter(os.Stdout)
	cp.seenActionIDs.ids = make(map[string]int)
	return cp, nil
}

// Run starts the cache program and processes requests concurrently.
func (cp *CacheProg) Run() error {
	// Every return path below waits for in-flight requests first, so the
	// stats file is written once all counters are final.
	if cp.statsDir != "" {
		defer func() {
			if _, err := cp.writeStatsFile(cp.statsDir); err != nil {
				cp.logger.Warn("failed to write stats file", "dir", cp.statsDir, "error", err)
			}
		}()
	}

	// Send initial response with capabilities
	if err := cp.sendInitialResponse(); err != nil {
		return fmt.Errorf("failed to send initial response: %w", err)
	}

	var wg sync.WaitGroup
	errChan := make(chan error, 1)
	done := make(chan struct{})

	// Process requests concurrently
	for {
		req, err := cp.readRequest()
		if err == io.EOF {
			break
		}
		if err != nil {
			// Wait for any in-flight requests to complete
			wg.Wait()
			return fmt.Errorf("failed to read request: %w", err)
		}

		requestLogger := cp.logger.With("command", req.Command, "actionID", hex.EncodeToString(req.ActionID))

		// Check if this is a close command
		if req.Command == CmdClose {
			requestLogger.Debug("close command received, waiting for pending requests to complete")
			// Wait for all pending requests to complete before handling close
			wg.Wait()
			requestLogger.Debug("pending requests completed, handling close command in backend")
			resp, err := cp.handleRequest(req)
			if err != nil {
				requestLogger.Error("failed to handle close request in backend", "error", err)
				// Complation / testing will fail if cleanup fails, but we've already done all the
				// work and logged it, so just tell the compiler everything is fine so it can exit
				// cleanly.
				resp.Err = ""
			} else {
				requestLogger.Debug("close command handled in backend")
			}

			if err := cp.sendResponse(resp); err != nil {
				requestLogger.Error("failed to send close response, exiting...", "error", err)
				return fmt.Errorf("failed to send close response: %w", err)
			}
			requestLogger.Debug("close command received, exited successfully")
			break
		}

		// Process request concurrently
		wg.Add(1)
		go func(r *Request) {
			defer wg.Done()
			start := time.Now()
			resp, err := cp.handleRequest(r)
			if err != nil {
				requestLogger.Error("failed to handle request in backend", "command", req.Command, "error", err)
				resp.Err = err.Error()
			} else {
				requestLogger.Debug("command handled in backend", "duration", time.Since(start))
			}
			if err := cp.sendResponse(resp); err != nil {
				select {
				case errChan <- err:
				default:
				}
			}
		}(req)

		// Check for errors from goroutines
		select {
		case err := <-errChan:
			wg.Wait()
			return fmt.Errorf("failed to send response: %w", err)
		default:
		}
	}

	// Wait for all goroutines to complete
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case err := <-errChan:
		wg.Wait()
		return fmt.Errorf("failed to send response: %w", err)
	}

	// Print statistics if enabled
	if cp.printStats {
		var (
			getCount              = cp.getCount.Load()
			hitCount              = cp.hitCount.Load()
			localCacheHits        = cp.localCacheHits.Load()
			backendCacheHits      = cp.backendCacheHits.Load()
			putCount              = cp.putCount.Load()
			skippedPuts           = cp.skippedPuts.Load()
			duplicateGets         = cp.duplicateGets.Load()
			duplicatePuts         = cp.duplicatePuts.Load()
			deduplicatedGets      = cp.deduplicatedGets.Load()
			deduplicatedPuts      = cp.deduplicatedPuts.Load()
			retriedRequests       = cp.retriedRequests.Load()
			totalRetries          = cp.totalRetries.Load()
			unlockedRequests      = cp.unlockedRequests.Load()
			backendBytesRead      = cp.backendBytesRead.Load()
			backendBytesWritten   = cp.backendBytesWritten.Load()
			compressionBytesIn    = cp.compressionBytesIn.Load()
			compressionBytesOut   = cp.compressionBytesOut.Load()
			decompressionBytesIn  = cp.decompressionBytesIn.Load()
			decompressionBytesOut = cp.decompressionBytesOut.Load()
			missCount             = getCount - hitCount
			hitRate               = 0.0
			localHitRate          = 0.0
			backendHitRate        = 0.0
		)
		if getCount > 0 {
			hitRate = float64(hitCount) / float64(getCount) * 100
			localHitRate = float64(localCacheHits) / float64(getCount) * 100
			backendHitRate = float64(backendCacheHits) / float64(getCount) * 100
		}

		cp.seenActionIDs.Lock()
		uniqueActionIDs := len(cp.seenActionIDs.ids)
		cp.seenActionIDs.Unlock()

		totalOps := getCount + putCount

		fmt.Fprintf(os.Stderr, "Cache statistics:\n")
		fmt.Fprintf(os.Stderr, "  GET operations: %d (hits: %d, misses: %d, hit rate: %.1f%%)\n",
			getCount, hitCount, missCount, hitRate)
		fmt.Fprintf(os.Stderr, "    Local cache hits: %d (%.1f%% of GETs)\n",
			localCacheHits, localHitRate)
		fmt.Fprintf(os.Stderr, "    Backend cache hits: %d (%.1f%% of GETs)\n",
			backendCacheHits, backendHitRate)
		fmt.Fprintf(os.Stderr, "    Duplicate GETs: %d (%.1f%% of GETs)\n",
			duplicateGets, float64(duplicateGets)/float64(getCount)*100)
		fmt.Fprintf(os.Stderr, "    Deduplicated GETs (singleflight): %d (%.1f%% of GETs)\n",
			deduplicatedGets, float64(deduplicatedGets)/float64(getCount)*100)
		fmt.Fprintf(os.Stderr, "    Backend bytes read: %s\n", formatBytes(backendBytesRead))
		fmt.Fprintf(os.Stderr, "  PUT operations: %d\n", putCount)
		if skippedPuts > 0 {
			fmt.Fprintf(os.Stderr, "    Skipped PUTs (read-only mode): %d\n", skippedPuts)
		}
		fmt.Fprintf(os.Stderr, "    Duplicate PUTs: %d (%.1f%% of PUTs)\n",
			duplicatePuts, float64(duplicatePuts)/float64(putCount)*100)
		fmt.Fprintf(os.Stderr, "    Deduplicated PUTs (singleflight): %d (%.1f%% of PUTs)\n",
			deduplicatedPuts, float64(deduplicatedPuts)/float64(putCount)*100)
		fmt.Fprintf(os.Stderr, "    Backend bytes written: %s\n", formatBytes(backendBytesWritten))
		fmt.Fprintf(os.Stderr, "  Total operations: %d\n", totalOps)
		fmt.Fprintf(os.Stderr, "  Unique action IDs: %d\n", uniqueActionIDs)
		fmt.Fprintf(os.Stderr, "  Total backend bytes transferred: %s\n", formatBytes(backendBytesRead+backendBytesWritten))

		// Print compression statistics if compression is enabled
		if cp.compression {
			fmt.Fprintf(os.Stderr, "\nCompression statistics:\n")
			if compressionBytesIn > 0 {
				compressionRatio := float64(compressionBytesOut) / float64(compressionBytesIn) * 100
				spaceSaved := compressionBytesIn - compressionBytesOut
				fmt.Fprintf(os.Stderr, "  Compression (PUT): %s -> %s (%.1f%%, saved %s)\n",
					formatBytes(compressionBytesIn), formatBytes(compressionBytesOut),
					compressionRatio, formatBytes(spaceSaved))
			}
			if decompressionBytesIn > 0 {
				decompressionRatio := float64(decompressionBytesOut) / float64(decompressionBytesIn) * 100
				fmt.Fprintf(os.Stderr, "  Decompression (GET): %s -> %s (%.1f%% expansion)\n",
					formatBytes(decompressionBytesIn), formatBytes(decompressionBytesOut),
					decompressionRatio)
			}
			if compressionBytesIn == 0 && decompressionBytesIn == 0 {
				fmt.Fprintf(os.Stderr, "  No compression activity (compression enabled but no data compressed/decompressed)\n")
			}
		}
		if retriedRequests > 0 {
			avgRetries := float64(totalRetries) / float64(retriedRequests)
			fmt.Fprintf(os.Stderr, "  Retried requests: %d (%.1f%% of operations)\n",
				retriedRequests, float64(retriedRequests)/float64(totalOps)*100)
			fmt.Fprintf(os.Stderr, "  Total retries: %d (avg %.1f retries per failed request)\n",
				totalRetries, avgRetries)
		}
		if unlockedRequests > 0 {
			fmt.Fprintf(os.Stderr, "  Requests run without the lock (lock not acquired): %d (%.1f%% of operations)\n",
				unlockedRequests, float64(unlockedRequests)/float64(totalOps)*100)
		}

		// Print latency quantiles
		fmt.Fprintf(os.Stderr, "\nLatency quantiles (ms):\n")
		allStats := cp.latencyTracker.GetAllStats()
		if len(allStats) == 0 {
			fmt.Fprintf(os.Stderr, "  No latency data collected\n")
		} else {
			for _, stat := range allStats {
				fmt.Fprintf(os.Stderr, "%s\n", stat.String())
			}
		}
	}

	return nil
}

// statsFileVersion is the version of the JSON stats file schema. Bump it when
// fields are renamed or change meaning.
const statsFileVersion = 1

// statsFile is the JSON document written to the stats directory when a cache
// process exits. Counters are raw numbers so files can be summed.
type statsFile struct {
	Version   int       `json:"version"`
	PID       int       `json:"pid"`
	StartTime time.Time `json:"start_time"`
	EndTime   time.Time `json:"end_time"`

	Gets              int64 `json:"gets"`
	Hits              int64 `json:"hits"`
	Misses            int64 `json:"misses"`
	LocalHits         int64 `json:"local_hits"`
	BackendHits       int64 `json:"backend_hits"`
	DuplicateGets     int64 `json:"duplicate_gets"`
	DeduplicatedGets  int64 `json:"deduplicated_gets"`
	FailedGets        int64 `json:"failed_gets"`
	Puts              int64 `json:"puts"`
	SkippedPuts       int64 `json:"skipped_puts"`
	DuplicatePuts     int64 `json:"duplicate_puts"`
	DeduplicatedPuts  int64 `json:"deduplicated_puts"`
	FailedPuts        int64 `json:"failed_puts"`
	FailedBackendPuts int64 `json:"failed_backend_puts"`

	UniqueActionIDs       int64 `json:"unique_action_ids"`
	BackendBytesRead      int64 `json:"backend_bytes_read"`
	BackendBytesWritten   int64 `json:"backend_bytes_written"`
	CompressionBytesIn    int64 `json:"compression_bytes_in"`
	CompressionBytesOut   int64 `json:"compression_bytes_out"`
	DecompressionBytesIn  int64 `json:"decompression_bytes_in"`
	DecompressionBytesOut int64 `json:"decompression_bytes_out"`

	Latencies []latencyStats `json:"latencies"`
}

type latencyStats struct {
	Operation string  `json:"operation"`
	Count     int64   `json:"count"`
	SumMs     float64 `json:"sum_ms"`
	MinMs     float64 `json:"min_ms"`
	P50Ms     float64 `json:"p50_ms"`
	P90Ms     float64 `json:"p90_ms"`
	P95Ms     float64 `json:"p95_ms"`
	P99Ms     float64 `json:"p99_ms"`
	MaxMs     float64 `json:"max_ms"`
}

// writeStatsFile writes this process's statistics as JSON to a uniquely named
// file in dir, creating dir if needed, and returns the file's path. The file is
// written to a temporary name and renamed into place so readers never see a
// partial file.
func (cp *CacheProg) writeStatsFile(dir string) (string, error) {
	endTime := time.Now()
	getCount := cp.getCount.Load()
	hitCount := cp.hitCount.Load()

	cp.seenActionIDs.Lock()
	uniqueActionIDs := len(cp.seenActionIDs.ids)
	cp.seenActionIDs.Unlock()

	failedBackendPuts := cp.failedBackendPuts.Load()
	backend := cp.backend
	if d, ok := backend.(*backends.Debug); ok {
		backend = d.Unwrap()
	}
	if abw, ok := backend.(*backends.AsyncBackendWriter); ok {
		failedBackendPuts += abw.Stats().FailedPuts
	}

	allStats := cp.latencyTracker.GetAllStats()
	sort.Slice(allStats, func(i, j int) bool { return allStats[i].Operation < allStats[j].Operation })
	latencies := make([]latencyStats, 0, len(allStats))
	for _, s := range allStats {
		latencies = append(latencies, latencyStats{
			Operation: s.Operation,
			Count:     s.Count,
			SumMs:     s.Sum,
			MinMs:     s.Min,
			P50Ms:     s.P50,
			P90Ms:     s.P90,
			P95Ms:     s.P95,
			P99Ms:     s.P99,
			MaxMs:     s.Max,
		})
	}

	stats := statsFile{
		Version:   statsFileVersion,
		PID:       os.Getpid(),
		StartTime: cp.startTime,
		EndTime:   endTime,

		Gets:              getCount,
		Hits:              hitCount,
		Misses:            getCount - hitCount,
		LocalHits:         cp.localCacheHits.Load(),
		BackendHits:       cp.backendCacheHits.Load(),
		DuplicateGets:     cp.duplicateGets.Load(),
		DeduplicatedGets:  cp.deduplicatedGets.Load(),
		FailedGets:        cp.failedGets.Load(),
		Puts:              cp.putCount.Load(),
		SkippedPuts:       cp.skippedPuts.Load(),
		DuplicatePuts:     cp.duplicatePuts.Load(),
		DeduplicatedPuts:  cp.deduplicatedPuts.Load(),
		FailedPuts:        cp.failedPuts.Load(),
		FailedBackendPuts: failedBackendPuts,

		UniqueActionIDs:       int64(uniqueActionIDs),
		BackendBytesRead:      cp.backendBytesRead.Load(),
		BackendBytesWritten:   cp.backendBytesWritten.Load(),
		CompressionBytesIn:    cp.compressionBytesIn.Load(),
		CompressionBytesOut:   cp.compressionBytesOut.Load(),
		DecompressionBytesIn:  cp.decompressionBytesIn.Load(),
		DecompressionBytesOut: cp.decompressionBytesOut.Load(),

		Latencies: latencies,
	}

	data, err := json.MarshalIndent(stats, "", "  ")
	if err != nil {
		return "", fmt.Errorf("failed to marshal stats: %w", err)
	}
	data = append(data, '\n')

	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("failed to create stats directory: %w", err)
	}

	// The temp name deliberately does not match gobuildcache-stats-*.json.
	tmp, err := os.CreateTemp(dir, ".gobuildcache-stats-*.tmp")
	if err != nil {
		return "", fmt.Errorf("failed to create temp stats file: %w", err)
	}
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(tmp.Name())
		return "", fmt.Errorf("failed to write temp stats file: %w", err)
	}

	// Many cache processes can exit concurrently, so the name includes both
	// the exit time and the PID.
	path := filepath.Join(dir, fmt.Sprintf("gobuildcache-stats-%d-%d.json", endTime.UnixNano(), stats.PID))
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return "", fmt.Errorf("failed to rename stats file into place: %w", err)
	}
	return path, nil
}

// handleRequest processes a single request and returns a response.
func (cp *CacheProg) handleRequest(req *Request) (Response, error) {
	var resp Response
	resp.ID = req.ID

	switch req.Command {
	case CmdPut:
		return cp.handlePut(req)

	case CmdGet:
		return cp.handleGet(req)

	case CmdClose:
		if err := cp.backend.Close(); err != nil {
			resp.Err = err.Error()
			return resp, err
		}
		return resp, nil

	default:
		resp.Err = fmt.Sprintf("unknown command: %s", req.Command)
		return resp, fmt.Errorf("unknown command: %s", req.Command)
	}
}

// putResult holds the result of a Put operation for singleflight
type putResult struct {
	diskPath string
}

// doWithLock runs fn under the lock for key. If the lock can't be acquired, for
// example because another process holds it longer than the lock timeout, fn runs
// without it: failing the request would fail the build, and the lock only
// deduplicates work.
func (cp *CacheProg) doWithLock(cmd Cmd, key string, fn func() (interface{}, error)) (interface{}, error) {
	v, err := cp.locker.DoWithLock(key, fn)
	if !errors.Is(err, locking.ErrLockNotAcquired) {
		return v, err
	}

	cp.unlockedRequests.Add(1)
	cp.logger.Warn("running request without the lock",
		"command", cmd,
		"actionID", key,
		"error", err)
	return fn()
}

// handlePut processes a PUT request.
func (cp *CacheProg) handlePut(req *Request) (Response, error) {
	overallStart := time.Now()
	defer func() {
		cp.latencyTracker.Record("put_overall", time.Since(overallStart))
	}()

	var resp Response
	resp.ID = req.ID

	cp.putCount.Add(1)
	isDuplicate := cp.trackActionID(req.ActionID)
	if isDuplicate {
		cp.duplicatePuts.Add(1)
		if cp.debug {
			fmt.Fprintf(os.Stderr, "[DEBUG] PUT duplicate action ID: %s\n", hex.EncodeToString(req.ActionID))
		}
	}

	key := hex.EncodeToString(req.ActionID)
	v, err := cp.doWithLock(req.Command, key, func() (interface{}, error) {
		// Someone may have cached the result already, so check the local cache first
		// before doing anything expensive.
		localCacheCheckStart := time.Now()
		existingMeta := cp.localCache.check(req.ActionID)
		cp.latencyTracker.Record("put_local_cache_check", time.Since(localCacheCheckStart))

		// Go maps the returned disk path to req.OutputID, so an entry holding a different
		// output (e.g. from a non-reproducible build) must not be returned here.
		if existingMeta != nil && bytes.Equal(existingMeta.OutputID, req.OutputID) {
			return &putResult{diskPath: cp.localCache.getPath(existingMeta.OutputID)}, nil
		}

		// Read body into memory (we need to write it to both local cache and backend)
		var bodyData []byte
		if req.BodySize > 0 && req.Body != nil {
			bodyData = make([]byte, req.BodySize)
			n, err := io.ReadFull(req.Body, bodyData)
			if err != nil && err != io.EOF {
				return nil, fmt.Errorf("failed to read body: %w", err)
			}
			if int64(n) != req.BodySize {
				return nil, fmt.Errorf("size mismatch: expected %d, read %d", req.BodySize, n)
			}
		}

		// Write to local cache with metadata
		meta := localCacheMetadata{
			OutputID: req.OutputID,
			Size:     req.BodySize,
			PutTime:  time.Now(),
		}

		localCacheWriteStart := time.Now()
		diskPath, err := cp.localCache.writeWithMetadata(req.ActionID, bytes.NewReader(bodyData), meta)
		cp.latencyTracker.Record("put_local_cache_write", time.Since(localCacheWriteStart))

		if err != nil {
			return nil, fmt.Errorf("failed to write to local cache: %w", err)
		}

		// In read-only mode, skip backend write but keep local cache
		if cp.readOnly {
			cp.skippedPuts.Add(1)
			if cp.debug {
				fmt.Fprintf(os.Stderr, "[DEBUG] PUT backend write skipped (read-only mode): %s\n", hex.EncodeToString(req.ActionID))
			}
			return &putResult{diskPath: diskPath}, nil
		}

		var (
			backendPutStart = time.Now()
			dataToStore     []byte
			dataSize        int64
		)
		if cp.compression && req.BodySize > 0 {
			compressStart := time.Now()
			compressed, err := compressData(bodyData)
			cp.latencyTracker.Record("put_compression", time.Since(compressStart))

			if err != nil {
				return nil, fmt.Errorf("failed to compress data: %w", err)
			}

			dataToStore = compressed
			dataSize = int64(len(compressed))

			cp.compressionBytesIn.Add(req.BodySize)
			cp.compressionBytesOut.Add(dataSize)
		} else {
			dataToStore = bodyData
			dataSize = req.BodySize
		}

		backendKey := cp.generateBackendKey(req.ActionID)
		err = cp.backend.Put(backendKey, req.OutputID, bytes.NewReader(dataToStore), dataSize)
		cp.latencyTracker.Record("put_backend", time.Since(backendPutStart))

		if err != nil {
			// Local cache is still valid even if backend fails
			cp.failedBackendPuts.Add(1)
			cp.logger.Warn("backend PUT failed, but local cache succeeded",
				"actionID", hex.EncodeToString(req.ActionID),
				"error", err)
		} else {
			// Track bytes written to backend on success (actual bytes transferred)
			cp.backendBytesWritten.Add(dataSize)
		}

		return &putResult{diskPath: diskPath}, nil
	})

	if err != nil {
		cp.failedPuts.Add(1)
		resp.Err = err.Error()
		return resp, err
	}

	result := v.(*putResult)
	resp.DiskPath = result.diskPath
	return resp, nil
}

// getResult holds the result of a Get operation for singleflight
type getResult struct {
	outputID       []byte
	diskPath       string
	size           int64
	putTime        *time.Time
	miss           bool
	fromLocalCache bool // true if hit was from local cache, false if from backend
}

// handleGet processes a GET request.
func (cp *CacheProg) handleGet(req *Request) (Response, error) {
	overallStart := time.Now()
	defer func() {
		cp.latencyTracker.Record("get_overall", time.Since(overallStart))
	}()

	var resp Response
	resp.ID = req.ID

	cp.getCount.Add(1)
	isDuplicate := cp.trackActionID(req.ActionID)
	if isDuplicate {
		cp.duplicateGets.Add(1)
		if cp.debug {
			fmt.Fprintf(os.Stderr, "[DEBUG] GET duplicate action ID: %s\n", hex.EncodeToString(req.ActionID))
		}
	}

	key := hex.EncodeToString(req.ActionID)
	v, err := cp.doWithLock(req.Command, key, func() (interface{}, error) {
		// Check local cache first
		localCacheCheckStart := time.Now()
		meta := cp.localCache.check(req.ActionID)
		cp.latencyTracker.Record("get_local_cache_check", time.Since(localCacheCheckStart))

		if meta != nil {
			// Local cache hit with metadata
			diskPath := cp.localCache.getPath(meta.OutputID)

			return &getResult{
				outputID:       meta.OutputID,
				diskPath:       diskPath,
				size:           meta.Size,
				putTime:        &meta.PutTime,
				miss:           false,
				fromLocalCache: true,
			}, nil
		}

		// Local cache miss - get from backend
		backendGetStart := time.Now()
		backendKey := cp.generateBackendKey(req.ActionID)
		outputID, body, size, putTime, miss, err := cp.backend.Get(backendKey)
		cp.latencyTracker.Record("get_backend", time.Since(backendGetStart))

		if err != nil {
			return cp.handleBackendGetError(req.ActionID, err)
		}

		if miss {
			// Backend miss
			return &getResult{
				miss: true,
			}, nil
		}

		// Backend hit - decompress if needed, then write to local cache with metadata
		defer body.Close()

		var (
			dataToCache io.Reader
			actualSize  int64
			bodyReadErr error
		)

		if cp.compression && size > 0 {
			// Read compressed data from backend
			compressedData, err := io.ReadAll(body)
			if err != nil {
				return cp.handleBackendGetError(req.ActionID, fmt.Errorf("failed to read compressed data from backend: %w", err))
			}

			// Decompress data
			decompressStart := time.Now()
			decompressed, err := decompressData(compressedData)
			cp.latencyTracker.Record("get_decompression", time.Since(decompressStart))

			if err != nil {
				return cp.handleBackendGetError(req.ActionID, fmt.Errorf("failed to decompress data: %w", err))
			}

			// Track decompression statistics
			cp.decompressionBytesIn.Add(size)
			cp.decompressionBytesOut.Add(int64(len(decompressed)))

			dataToCache = bytes.NewReader(decompressed)
			actualSize = int64(len(decompressed))
		} else {
			dataToCache = &errTrackingReader{r: body, err: &bodyReadErr}
			actualSize = size
		}

		metaForWrite := localCacheMetadata{
			OutputID: outputID,
			Size:     actualSize,
			PutTime:  *putTime,
		}

		localCacheWriteStart := time.Now()
		diskPath, err := cp.localCache.writeWithMetadata(req.ActionID, dataToCache, metaForWrite)
		cp.latencyTracker.Record("get_local_cache_write", time.Since(localCacheWriteStart))

		if err != nil {
			if bodyReadErr != nil {
				return cp.handleBackendGetError(req.ActionID, fmt.Errorf("failed to read data from backend: %w", bodyReadErr))
			}
			cp.logger.Warn("failed to write to local cache after backend hit",
				"actionID", hex.EncodeToString(req.ActionID),
				"error", err)
			return nil, fmt.Errorf("failed to cache locally: %w", err)
		}

		// Backend hit - track bytes read from backend (compressed size)
		cp.backendBytesRead.Add(size)

		return &getResult{
			outputID:       outputID,
			diskPath:       diskPath,
			size:           actualSize,
			putTime:        putTime,
			miss:           false,
			fromLocalCache: false,
		}, nil
	})

	if err != nil {
		cp.failedGets.Add(1)
		resp.Err = err.Error()
		resp.Miss = true
		return resp, err
	}

	result := v.(*getResult)
	resp.Miss = result.miss
	if !result.miss {
		cp.hitCount.Add(1)
		if result.fromLocalCache {
			cp.localCacheHits.Add(1)
		} else {
			cp.backendCacheHits.Add(1)
		}
		resp.OutputID = result.outputID
		resp.DiskPath = result.diskPath
		resp.Size = result.size
		resp.Time = result.putTime
	}
	return resp, nil
}

// handleBackendGetError either propagates err (default) or, when
// backendFallback is enabled, records the failure and converts it into a clean
// cache miss so Go rebuilds locally instead of failing the build.
func (cp *CacheProg) handleBackendGetError(actionID []byte, err error) (*getResult, error) {
	if !cp.backendFallback {
		return nil, err
	}
	cp.failedGets.Add(1)
	cp.logger.Warn("backend GET failed, treating as cache miss",
		"actionID", hex.EncodeToString(actionID),
		"error", err)
	return &getResult{miss: true}, nil
}

// errTrackingReader records the first non-EOF error returned by r so handleGet
// can distinguish a backend body read failure from a local disk write failure
// when streaming an uncompressed object into the local cache.
type errTrackingReader struct {
	r   io.Reader
	err *error
}

func (e *errTrackingReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && err != io.EOF && *e.err == nil {
		*e.err = err
	}
	return n, err
}

// sendResponse sends a response to stdout (thread-safe).
func (cp *CacheProg) sendResponse(resp Response) error {
	data, err := json.Marshal(resp)
	if err != nil {
		return fmt.Errorf("failed to marshal response: %w", err)
	}

	cp.writer.Lock()
	defer cp.writer.Unlock()

	if _, err := cp.writer.w.Write(data); err != nil {
		return fmt.Errorf("failed to write response: %w", err)
	}

	if err := cp.writer.w.WriteByte('\n'); err != nil {
		return fmt.Errorf("failed to write newline: %w", err)
	}

	return cp.writer.w.Flush()
}

// sendInitialResponse sends the initial response with capabilities.
func (cp *CacheProg) sendInitialResponse() error {
	return cp.sendResponse(Response{
		ID:            0,
		KnownCommands: []Cmd{CmdPut, CmdGet, CmdClose},
	})
}

// readLine reads a line from stdin, skipping empty lines.
func (cp *CacheProg) readLine() ([]byte, error) {
	for {
		line, err := cp.reader.ReadBytes('\n')
		if err != nil {
			return nil, err
		}

		// Remove trailing newline
		line = line[:len(line)-1]

		// Skip empty lines
		if len(strings.TrimSpace(string(line))) > 0 {
			return line, nil
		}
	}
}

// readRequest reads a request from stdin.
func (cp *CacheProg) readRequest() (*Request, error) {
	// Read the request line
	line, err := cp.readLine()
	if err != nil {
		if err == io.EOF {
			return nil, io.EOF
		}
		return nil, fmt.Errorf("failed to read request: %w", err)
	}

	var req Request
	if err := json.Unmarshal(line, &req); err != nil {
		return nil, fmt.Errorf("failed to unmarshal request: %w (line: %q)", err, string(line))
	}

	// For "put" commands with BodySize > 0, read the base64 body on the next line
	if req.Command == CmdPut && req.BodySize > 0 {
		// Read the body line
		bodyLine, err := cp.readLine()
		if err != nil {
			if err == io.EOF {
				// EOF reached without finding body - connection closed
				return nil, io.EOF
			}
			return nil, fmt.Errorf("error reading body line: %w", err)
		}

		// The body is sent as a base64-encoded JSON string (a JSON string literal)
		var base64Str string
		if err := json.Unmarshal(bodyLine, &base64Str); err != nil {
			return nil, fmt.Errorf("failed to unmarshal body as JSON string: %w (line: %q)", err, string(bodyLine))
		}

		bodyData, err := base64.StdEncoding.DecodeString(base64Str)
		if err != nil {
			return nil, fmt.Errorf("failed to decode base64 body: %w", err)
		}

		req.Body = strings.NewReader(string(bodyData))
	}

	return &req, nil
}

// trackActionID records an action ID and returns whether it's a duplicate.
func (cp *CacheProg) trackActionID(actionID []byte) bool {
	actionIDStr := hex.EncodeToString(actionID)

	cp.seenActionIDs.Lock()
	defer cp.seenActionIDs.Unlock()

	count := cp.seenActionIDs.ids[actionIDStr]
	cp.seenActionIDs.ids[actionIDStr] = count + 1

	return count > 0 // It's a duplicate if we've seen it before
}

// generateBackendKey generates the key to use for backend storage operations.
// This allows for versioning, prefixing, or other key transformations.
func (cp *CacheProg) generateBackendKey(actionID []byte) []byte {
	return []byte(fileFormatVersion + hex.EncodeToString(actionID))
}

// formatBytes formats a byte count as a human-readable string.
func formatBytes(bytes int64) string {
	const (
		KB = 1024
		MB = KB * 1024
		GB = MB * 1024
		TB = GB * 1024
	)

	if bytes < KB {
		return fmt.Sprintf("%d B", bytes)
	} else if bytes < MB {
		return fmt.Sprintf("%.2f KB", float64(bytes)/KB)
	} else if bytes < GB {
		return fmt.Sprintf("%.2f MB", float64(bytes)/MB)
	} else if bytes < TB {
		return fmt.Sprintf("%.2f GB", float64(bytes)/GB)
	}
	return fmt.Sprintf("%.2f TB", float64(bytes)/TB)
}

// compressData compresses data using LZ4 and returns the compressed bytes.
func compressData(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	writer := lz4.NewWriter(&buf)

	if _, err := writer.Write(data); err != nil {
		writer.Close()
		return nil, fmt.Errorf("failed to write to LZ4 compressor: %w", err)
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to close LZ4 compressor: %w", err)
	}

	return buf.Bytes(), nil
}

// decompressData decompresses LZ4-compressed data.
func decompressData(data []byte) ([]byte, error) {
	reader := lz4.NewReader(bytes.NewReader(data))

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, reader); err != nil {
		return nil, fmt.Errorf("failed to decompress LZ4 data: %w", err)
	}

	return buf.Bytes(), nil
}
