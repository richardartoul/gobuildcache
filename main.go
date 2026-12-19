package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/richardartoul/gobuildcache/pkg/backends"
	"github.com/richardartoul/gobuildcache/pkg/locking"
)

// Global flags
var (
	debug           bool
	printStats      bool
	statsDir        string
	backendType     string
	lockingType     string
	lockDir         string
	lockTimeout     time.Duration
	cacheDir        string
	s3Bucket        string
	s3Prefix        string
	gcsBucket       string
	gcsPrefix       string
	azblobContainer string
	azblobPrefix    string
	errorRate       float64
	compression     bool
	asyncBackend    bool
	readOnly        bool
	backendFallback bool
	backendTimeout  time.Duration
)

func main() {
	// Check if we have a subcommand
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		subcommand := os.Args[1]

		switch subcommand {
		case "clear":
			runClearCommand()
			return
		case "clear-local":
			runClearLocalCommand()
			return
		case "clear-remote":
			runClearRemoteCommand()
			return
		case "help", "-h", "--help":
			printHelp()
			return
		default:
			fmt.Fprintf(os.Stderr, "Unknown subcommand: %s\n\n", subcommand)
			printHelp()
			os.Exit(1)
		}
	}

	// No subcommand or starts with -, run the server
	runServerCommand()
}

func runServerCommand() {
	// Get defaults from environment variables.
	// All variables support both GOBUILDCACHE_<KEY> and <KEY> forms, with prefixed taking precedence.
	var (
		serverFlags            = flag.NewFlagSet("server", flag.ExitOnError)
		debugDefault           = getEnvBoolWithPrefix("DEBUG", false)
		printStatsDefault      = getEnvBoolWithPrefix("PRINT_STATS", true)
		statsDirDefault        = getEnvWithPrefix("STATS_DIR", "")
		backendDefault         = getEnvWithPrefix("BACKEND_TYPE", getEnv("BACKEND", "disk"))
		lockTypeDefault        = getEnvWithPrefix("LOCK_TYPE", "fslock")
		lockDirDefault         = getEnvWithPrefix("LOCK_DIR", filepath.Join(os.TempDir(), "gobuildcache", "locks"))
		lockTimeoutDefault     = getEnvDurationWithPrefix("LOCK_TIMEOUT", locking.DefaultLockTimeout)
		cacheDirDefault        = getEnvWithPrefix("CACHE_DIR", filepath.Join(os.TempDir(), "gobuildcache", "cache"))
		s3BucketDefault        = getEnvWithPrefix("S3_BUCKET", "")
		s3PrefixDefault        = getEnvWithPrefix("S3_PREFIX", "gobuildcache/")
		gcsBucketDefault       = getEnvWithPrefix("GCS_BUCKET", "")
		gcsPrefixDefault       = getEnvWithPrefix("GCS_PREFIX", "gobuildcache/")
		azblobContainerDefault = getEnvWithPrefix("AZBLOB_CONTAINER", "")
		azblobPrefixDefault    = getEnvWithPrefix("AZBLOB_PREFIX", "gobuildcache/")
		errorRateDefault       = getEnvFloatWithPrefix("ERROR_RATE", 0.0)
		compressionDefault     = getEnvBoolWithPrefix("COMPRESSION", true)
		asyncBackendDefault    = getEnvBoolWithPrefix("ASYNC_BACKEND", true)
		readOnlyDefault        = getEnvBoolWithPrefix("READ_ONLY", false)
		backendFallbackDefault = getEnvBoolWithPrefix("BACKEND_FALLBACK", false)
		backendTimeoutDefault  = getEnvDurationWithPrefix("BACKEND_TIMEOUT", backends.DefaultBackendTimeout)
	)
	serverFlags.BoolVar(&debug, "debug", debugDefault, "Enable debug logging to stderr (env: DEBUG)")
	serverFlags.BoolVar(&printStats, "stats", printStatsDefault, "Print cache statistics on exit (env: PRINT_STATS)")
	serverFlags.StringVar(&statsDir, "stats-dir", statsDirDefault, "Directory to write a JSON statistics file to on exit, one file per process; empty disables (env: STATS_DIR)")
	serverFlags.StringVar(&backendType, "backend", backendDefault, "Backend type: disk (local only), s3, gcs, azblob (env: BACKEND_TYPE)")
	serverFlags.StringVar(&lockingType, "lock-type", lockTypeDefault, "Locking type: memory (in-memory), fslock (filesystem) (env: LOCK_TYPE)")
	serverFlags.StringVar(&lockDir, "lock-dir", lockDirDefault, "Lock directory for fslock (env: LOCK_DIR)")
	serverFlags.DurationVar(&lockTimeout, "lock-timeout", lockTimeoutDefault, "How long to wait for an fslock before running the request without it (env: LOCK_TIMEOUT)")
	serverFlags.StringVar(&cacheDir, "cache-dir", cacheDirDefault, "Local cache directory (env: CACHE_DIR)")
	serverFlags.StringVar(&s3Bucket, "s3-bucket", s3BucketDefault, "S3 bucket name (required for s3 backend) (env: S3_BUCKET)")
	serverFlags.StringVar(&s3Prefix, "s3-prefix", s3PrefixDefault, "S3 key prefix (optional) (env: S3_PREFIX)")
	serverFlags.StringVar(&gcsBucket, "gcs-bucket", gcsBucketDefault, "GCS bucket name (required for gcs backend) (env: GCS_BUCKET)")
	serverFlags.StringVar(&gcsPrefix, "gcs-prefix", gcsPrefixDefault, "GCS object prefix (optional) (env: GCS_PREFIX)")
	serverFlags.StringVar(&azblobContainer, "azblob-container", azblobContainerDefault, "Azure container name (required for azblob backend) (env: AZBLOB_CONTAINER)")
	serverFlags.StringVar(&azblobPrefix, "azblob-prefix", azblobPrefixDefault, "Azure blob prefix (optional) (env: AZBLOB_PREFIX)")
	serverFlags.Float64Var(&errorRate, "error-rate", errorRateDefault, "Error injection rate (0.0-1.0) for testing error handling (env: ERROR_RATE)")
	serverFlags.BoolVar(&compression, "compression", compressionDefault, "Enable LZ4 compression for backend storage (env: COMPRESSION)")
	serverFlags.BoolVar(&asyncBackend, "async-backend", asyncBackendDefault, "Enable async backend writer for non-blocking PUT operations (env: ASYNC_BACKEND)")
	serverFlags.BoolVar(&readOnly, "read-only", readOnlyDefault, "Read-only mode: allow cache reads but skip writes (env: READ_ONLY)")
	serverFlags.BoolVar(&backendFallback, "backend-fallback", backendFallbackDefault, "Fall back to the local cache on backend errors instead of failing the build (env: BACKEND_FALLBACK)")
	serverFlags.DurationVar(&backendTimeout, "backend-timeout", backendTimeoutDefault, "Per-request timeout for remote backend operations, e.g. 30s; 0 disables (env: BACKEND_TIMEOUT)")

	serverFlags.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s [flags]\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "Run the Go build cache server.\n\n")
		fmt.Fprintf(os.Stderr, "Flags (can also be set via environment variables):\n")
		serverFlags.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\nEnvironment Variables:\n")
		fmt.Fprintf(os.Stderr, "  All variables support both GOBUILDCACHE_<KEY> and <KEY> forms.\n")
		fmt.Fprintf(os.Stderr, "  The prefixed version takes precedence if both are set.\n\n")
		fmt.Fprintf(os.Stderr, "  DEBUG            Enable debug logging (true/false)\n")
		fmt.Fprintf(os.Stderr, "  PRINT_STATS      Print cache statistics on exit (true/false)\n")
		fmt.Fprintf(os.Stderr, "  STATS_DIR        Directory for per-process JSON statistics files written on exit\n")
		fmt.Fprintf(os.Stderr, "  BACKEND_TYPE     Backend type (disk, s3, gcs, azblob)\n")
		fmt.Fprintf(os.Stderr, "  LOCK_TYPE        Deduplication type (memory, fslock)\n")
		fmt.Fprintf(os.Stderr, "  LOCK_DIR         Lock directory for fslock\n")
		fmt.Fprintf(os.Stderr, "  LOCK_TIMEOUT     How long to wait for an fslock (e.g. 5s)\n")
		fmt.Fprintf(os.Stderr, "  CACHE_DIR        Local cache directory\n")
		fmt.Fprintf(os.Stderr, "  S3_BUCKET        S3 bucket name\n")
		fmt.Fprintf(os.Stderr, "  S3_PREFIX        S3 key prefix\n")
		fmt.Fprintf(os.Stderr, "  GCS_BUCKET       GCS bucket name\n")
		fmt.Fprintf(os.Stderr, "  GCS_PREFIX       GCS object prefix\n")
		fmt.Fprintf(os.Stderr, "  GCS_ACCESS_TOKEN GCS OAuth2 access token (bypasses ADC)\n")
		fmt.Fprintf(os.Stderr, "  AZBLOB_CONTAINER  Azure container name\n")
		fmt.Fprintf(os.Stderr, "  AZBLOB_PREFIX     Azure blob prefix\n")
		fmt.Fprintf(os.Stderr, "  AZURE_ACCOUNT    Azure storage account name (used with DefaultAzureCredential)\n")
		fmt.Fprintf(os.Stderr, "  AZURE_STORAGE_CONNECTION_STRING  Azure connection string (takes precedence over AZURE_ACCOUNT)\n")
		fmt.Fprintf(os.Stderr, "  COMPRESSION      Enable LZ4 compression (true/false)\n")
		fmt.Fprintf(os.Stderr, "  ASYNC_BACKEND    Enable async backend writer (true/false)\n")
		fmt.Fprintf(os.Stderr, "  READ_ONLY        Read-only mode: allow reads, skip writes (true/false)\n")
		fmt.Fprintf(os.Stderr, "  BACKEND_FALLBACK Fall back to the local cache on backend errors (true/false)\n")
		fmt.Fprintf(os.Stderr, "  BACKEND_TIMEOUT  Per-request timeout for remote backend operations, e.g. 30s (0 disables)\n")
		fmt.Fprintf(os.Stderr, "\nNote: Command-line flags take precedence over environment variables.\n")
		fmt.Fprintf(os.Stderr, "\nExamples:\n")
		fmt.Fprintf(os.Stderr, "  # Run with disk backend using flags:\n")
		fmt.Fprintf(os.Stderr, "  %s -cache-dir=/var/cache/go\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  # Run with S3 backend using flags:\n")
		fmt.Fprintf(os.Stderr, "  %s -backend=s3 -s3-bucket=my-cache-bucket\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  # Run with GCS backend using flags:\n")
		fmt.Fprintf(os.Stderr, "  %s -backend=gcs -gcs-bucket=my-cache-bucket\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  # Run with Azure backend using flags:\n")
		fmt.Fprintf(os.Stderr, "  %s -backend=azblob -azblob-container=my-cache-container\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  # Run with environment variables (prefixed form):\n")
		fmt.Fprintf(os.Stderr, "  GOBUILDCACHE_BACKEND_TYPE=s3 GOBUILDCACHE_S3_BUCKET=my-cache-bucket %s\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  # Run with environment variables (unprefixed form, also supported):\n")
		fmt.Fprintf(os.Stderr, "  BACKEND_TYPE=s3 S3_BUCKET=my-cache-bucket %s\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  BACKEND_TYPE=gcs GCS_BUCKET=my-cache-bucket %s\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  # Mix environment variables and flags (flags override env):\n")
		fmt.Fprintf(os.Stderr, "  GOBUILDCACHE_BACKEND_TYPE=s3 %s -s3-bucket=my-cache-bucket -debug\n", os.Args[0])
	}

	serverFlags.Parse(os.Args[1:])
	runServer()
}

func runClearCommand() {
	// Get defaults from environment variables.
	// All variables support both GOBUILDCACHE_<KEY> and <KEY> forms, with prefixed taking precedence.
	var (
		clearFlags             = flag.NewFlagSet("clear", flag.ExitOnError)
		debugDefault           = getEnvBoolWithPrefix("DEBUG", false)
		backendDefault         = getEnvWithPrefix("BACKEND_TYPE", getEnv("BACKEND", "disk"))
		cacheDirDefault        = getEnvWithPrefix("CACHE_DIR", filepath.Join(os.TempDir(), "gobuildcache", "cache"))
		s3BucketDefault        = getEnvWithPrefix("S3_BUCKET", "")
		s3PrefixDefault        = getEnvWithPrefix("S3_PREFIX", "")
		gcsBucketDefault       = getEnvWithPrefix("GCS_BUCKET", "")
		gcsPrefixDefault       = getEnvWithPrefix("GCS_PREFIX", "")
		azblobContainerDefault = getEnvWithPrefix("AZBLOB_CONTAINER", "")
		azblobPrefixDefault    = getEnvWithPrefix("AZBLOB_PREFIX", "")
	)
	clearFlags.BoolVar(&debug, "debug", debugDefault, "Enable debug logging to stderr (env: DEBUG)")
	clearFlags.StringVar(&backendType, "backend", backendDefault, "Backend type: disk (local only), s3, gcs, azblob (env: BACKEND_TYPE)")
	clearFlags.StringVar(&cacheDir, "cache-dir", cacheDirDefault, "Local cache directory (env: CACHE_DIR)")
	clearFlags.StringVar(&s3Bucket, "s3-bucket", s3BucketDefault, "S3 bucket name (required for s3 backend) (env: S3_BUCKET)")
	clearFlags.StringVar(&s3Prefix, "s3-prefix", s3PrefixDefault, "S3 key prefix (optional) (env: S3_PREFIX)")
	clearFlags.StringVar(&gcsBucket, "gcs-bucket", gcsBucketDefault, "GCS bucket name (required for gcs backend) (env: GCS_BUCKET)")
	clearFlags.StringVar(&gcsPrefix, "gcs-prefix", gcsPrefixDefault, "GCS object prefix (optional) (env: GCS_PREFIX)")
	clearFlags.StringVar(&azblobContainer, "azblob-container", azblobContainerDefault, "Azure container name (required for azblob backend) (env: AZBLOB_CONTAINER)")
	clearFlags.StringVar(&azblobPrefix, "azblob-prefix", azblobPrefixDefault, "Azure blob prefix (optional) (env: AZBLOB_PREFIX)")

	clearFlags.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s clear [flags]\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "Clear all entries from the cache.\n\n")
		fmt.Fprintf(os.Stderr, "Flags (can also be set via environment variables):\n")
		clearFlags.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\nEnvironment Variables:\n")
		fmt.Fprintf(os.Stderr, "  All variables support both GOBUILDCACHE_<KEY> and <KEY> forms.\n")
		fmt.Fprintf(os.Stderr, "  The prefixed version takes precedence if both are set.\n\n")
		fmt.Fprintf(os.Stderr, "  DEBUG          Enable debug logging (true/false)\n")
		fmt.Fprintf(os.Stderr, "  PRINT_STATS    Print cache statistics on exit (true/false)\n")
		fmt.Fprintf(os.Stderr, "  BACKEND_TYPE   Backend type (disk, s3, gcs, azblob)\n")
		fmt.Fprintf(os.Stderr, "  CACHE_DIR      Local cache directory\n")
		fmt.Fprintf(os.Stderr, "  S3_BUCKET      S3 bucket name\n")
		fmt.Fprintf(os.Stderr, "  S3_PREFIX      S3 key prefix\n")
		fmt.Fprintf(os.Stderr, "  GCS_BUCKET     GCS bucket name\n")
		fmt.Fprintf(os.Stderr, "  GCS_PREFIX     GCS object prefix\n")
		fmt.Fprintf(os.Stderr, "  AZBLOB_CONTAINER  Azure container name\n")
		fmt.Fprintf(os.Stderr, "  AZBLOB_PREFIX     Azure blob prefix\n")
		fmt.Fprintf(os.Stderr, "  S3_TMP_DIR     Local temp directory for S3 backend\n")
		fmt.Fprintf(os.Stderr, "\nNote: Command-line flags take precedence over environment variables.\n")
		fmt.Fprintf(os.Stderr, "\nExamples:\n")
		fmt.Fprintf(os.Stderr, "  # Clear disk cache using flags:\n")
		fmt.Fprintf(os.Stderr, "  %s clear -cache-dir=/var/cache/go\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  # Clear S3 cache using flags:\n")
		fmt.Fprintf(os.Stderr, "  %s clear -backend=s3 -s3-bucket=my-cache-bucket\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  # Clear GCS cache using flags:\n")
		fmt.Fprintf(os.Stderr, "  %s clear -backend=gcs -gcs-bucket=my-cache-bucket\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  # Clear Azure cache using flags:\n")
		fmt.Fprintf(os.Stderr, "  %s clear -backend=azblob -azblob-container=my-cache-container\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  # Clear using environment variables:\n")
		fmt.Fprintf(os.Stderr, "  GOBUILDCACHE_BACKEND_TYPE=s3 GOBUILDCACHE_S3_BUCKET=my-cache-bucket %s clear\n", os.Args[0])
	}

	clearFlags.Parse(os.Args[2:])
	runClear()
}

func runClearLocalCommand() {
	// Get defaults from environment variables.
	// All variables support both GOBUILDCACHE_<KEY> and <KEY> forms, with prefixed taking precedence.
	var (
		clearLocalFlags = flag.NewFlagSet("clear-local", flag.ExitOnError)
		debugDefault    = getEnvBoolWithPrefix("DEBUG", false)
		cacheDirDefault = getEnvWithPrefix("CACHE_DIR", filepath.Join(os.TempDir(), "gobuildcache", "cache"))
	)
	clearLocalFlags.BoolVar(&debug, "debug", debugDefault, "Enable debug logging to stderr (env: DEBUG)")
	clearLocalFlags.StringVar(&cacheDir, "cache-dir", cacheDirDefault, "Local cache directory (env: CACHE_DIR)")

	clearLocalFlags.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s clear-local [flags]\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "Clear only the local filesystem cache directory.\n\n")
		fmt.Fprintf(os.Stderr, "Flags (can also be set via environment variables):\n")
		clearLocalFlags.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\nEnvironment Variables:\n")
		fmt.Fprintf(os.Stderr, "  All variables support both GOBUILDCACHE_<KEY> and <KEY> forms.\n")
		fmt.Fprintf(os.Stderr, "  The prefixed version takes precedence if both are set.\n\n")
		fmt.Fprintf(os.Stderr, "  DEBUG          Enable debug logging (true/false)\n")
		fmt.Fprintf(os.Stderr, "  CACHE_DIR      Local cache directory\n")
		fmt.Fprintf(os.Stderr, "\nNote: Command-line flags take precedence over environment variables.\n")
		fmt.Fprintf(os.Stderr, "\nExamples:\n")
		fmt.Fprintf(os.Stderr, "  # Clear local cache using default directory:\n")
		fmt.Fprintf(os.Stderr, "  %s clear-local\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  # Clear local cache using custom directory:\n")
		fmt.Fprintf(os.Stderr, "  %s clear-local -cache-dir=/var/cache/go\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  # Clear using environment variables:\n")
		fmt.Fprintf(os.Stderr, "  GOBUILDCACHE_CACHE_DIR=/var/cache/go %s clear-local\n", os.Args[0])
	}

	clearLocalFlags.Parse(os.Args[2:])

	// Clear the local cache directory
	if err := clearLocalCache(cacheDir); err != nil {
		fmt.Fprintf(os.Stderr, "Error clearing local cache: %v\n", err)
		os.Exit(1)
	}

	fmt.Fprintf(os.Stdout, "Local cache cleared successfully\n")
}

func runClearRemoteCommand() {
	// Get defaults from environment variables.
	// All variables support both GOBUILDCACHE_<KEY> and <KEY> forms, with prefixed taking precedence.
	var (
		clearRemoteFlags       = flag.NewFlagSet("clear-remote", flag.ExitOnError)
		debugDefault           = getEnvBoolWithPrefix("DEBUG", false)
		backendDefault         = getEnvWithPrefix("BACKEND_TYPE", getEnv("BACKEND", "disk"))
		s3BucketDefault        = getEnvWithPrefix("S3_BUCKET", "")
		s3PrefixDefault        = getEnvWithPrefix("S3_PREFIX", "")
		gcsBucketDefault       = getEnvWithPrefix("GCS_BUCKET", "")
		gcsPrefixDefault       = getEnvWithPrefix("GCS_PREFIX", "")
		azblobContainerDefault = getEnvWithPrefix("AZBLOB_CONTAINER", "")
		azblobPrefixDefault    = getEnvWithPrefix("AZBLOB_PREFIX", "")
	)
	clearRemoteFlags.BoolVar(&debug, "debug", debugDefault, "Enable debug logging to stderr (env: DEBUG)")
	clearRemoteFlags.StringVar(&backendType, "backend", backendDefault, "Backend type: disk, s3, gcs, azblob (env: BACKEND_TYPE)")
	clearRemoteFlags.StringVar(&s3Bucket, "s3-bucket", s3BucketDefault, "S3 bucket name (required for s3 backend) (env: S3_BUCKET)")
	clearRemoteFlags.StringVar(&s3Prefix, "s3-prefix", s3PrefixDefault, "S3 key prefix (optional) (env: S3_PREFIX)")
	clearRemoteFlags.StringVar(&gcsBucket, "gcs-bucket", gcsBucketDefault, "GCS bucket name (required for gcs backend) (env: GCS_BUCKET)")
	clearRemoteFlags.StringVar(&gcsPrefix, "gcs-prefix", gcsPrefixDefault, "GCS object prefix (optional) (env: GCS_PREFIX)")
	clearRemoteFlags.StringVar(&azblobContainer, "azblob-container", azblobContainerDefault, "Azure container name (required for azblob backend) (env: AZBLOB_CONTAINER)")
	clearRemoteFlags.StringVar(&azblobPrefix, "azblob-prefix", azblobPrefixDefault, "Azure blob prefix (optional) (env: AZBLOB_PREFIX)")

	clearRemoteFlags.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s clear-remote [flags]\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "Clear only the remote backend cache (e.g., S3).\n\n")
		fmt.Fprintf(os.Stderr, "Flags (can also be set via environment variables):\n")
		clearRemoteFlags.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\nEnvironment Variables:\n")
		fmt.Fprintf(os.Stderr, "  All variables support both GOBUILDCACHE_<KEY> and <KEY> forms.\n")
		fmt.Fprintf(os.Stderr, "  The prefixed version takes precedence if both are set.\n\n")
		fmt.Fprintf(os.Stderr, "  DEBUG          Enable debug logging (true/false)\n")
		fmt.Fprintf(os.Stderr, "  BACKEND_TYPE   Backend type (disk, s3, gcs, azblob)\n")
		fmt.Fprintf(os.Stderr, "  S3_BUCKET      S3 bucket name\n")
		fmt.Fprintf(os.Stderr, "  S3_PREFIX      S3 key prefix\n")
		fmt.Fprintf(os.Stderr, "  GCS_BUCKET     GCS bucket name\n")
		fmt.Fprintf(os.Stderr, "  GCS_PREFIX     GCS object prefix\n")
		fmt.Fprintf(os.Stderr, "  AZBLOB_CONTAINER  Azure container name\n")
		fmt.Fprintf(os.Stderr, "  AZBLOB_PREFIX     Azure blob prefix\n")
		fmt.Fprintf(os.Stderr, "\nNote: Command-line flags take precedence over environment variables.\n")
		fmt.Fprintf(os.Stderr, "\nExamples:\n")
		fmt.Fprintf(os.Stderr, "  # Clear S3 cache using flags:\n")
		fmt.Fprintf(os.Stderr, "  %s clear-remote -backend=s3 -s3-bucket=my-cache-bucket\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  # Clear GCS cache using flags:\n")
		fmt.Fprintf(os.Stderr, "  %s clear-remote -backend=gcs -gcs-bucket=my-cache-bucket\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  # Clear Azure cache using flags:\n")
		fmt.Fprintf(os.Stderr, "  %s clear-remote -backend=azblob -azblob-container=my-cache-container\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  # Clear S3 cache with prefix:\n")
		fmt.Fprintf(os.Stderr, "  %s clear-remote -backend=s3 -s3-bucket=my-cache-bucket -s3-prefix=myproject/\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  # Clear using environment variables:\n")
		fmt.Fprintf(os.Stderr, "  GOBUILDCACHE_BACKEND_TYPE=s3 GOBUILDCACHE_S3_BUCKET=my-cache-bucket %s clear-remote\n", os.Args[0])
	}

	clearRemoteFlags.Parse(os.Args[2:])

	// Create backend
	backend, err := createBackend()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating backend: %v\n", err)
		os.Exit(1)
	}
	defer backend.Close()

	// Clear the backend (remote storage)
	if err := backend.Clear(); err != nil {
		fmt.Fprintf(os.Stderr, "Error clearing backend cache: %v\n", err)
		os.Exit(1)
	}

	fmt.Fprintf(os.Stdout, "Remote cache cleared successfully\n")
}

func printHelp() {
	fmt.Fprintf(os.Stderr, "Usage: %s [command] [flags]\n\n", os.Args[0])
	fmt.Fprintf(os.Stderr, "A remote caching server for Go builds.\n\n")
	fmt.Fprintf(os.Stderr, "Commands:\n")
	fmt.Fprintf(os.Stderr, "  (no command)  Run the cache server (default)\n")
	fmt.Fprintf(os.Stderr, "  clear         Clear both local and remote cache entries\n")
	fmt.Fprintf(os.Stderr, "  clear-local   Clear only local cache directory\n")
	fmt.Fprintf(os.Stderr, "  clear-remote  Clear only remote backend cache\n")
	fmt.Fprintf(os.Stderr, "  help          Show this help message\n\n")
	fmt.Fprintf(os.Stderr, "Configuration:\n")
	fmt.Fprintf(os.Stderr, "  Flags can be set via command-line arguments or environment variables.\n")
	fmt.Fprintf(os.Stderr, "  Command-line flags take precedence over environment variables.\n\n")
	fmt.Fprintf(os.Stderr, "Run '%s [command] -h' for more information about a command.\n", os.Args[0])
}

func runServer() {
	// Create backend
	backend, err := createBackend()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating cache backend: %v\n", err)
		os.Exit(1)
	}
	defer backend.Close()

	lockingGroup, err := createLockingGroup()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating lock group: %v\n", err)
		os.Exit(1)
	}

	if readOnly && debug {
		fmt.Fprintf(os.Stderr, "[INFO] Read-only mode enabled: cache reads allowed, writes skipped\n")
	}

	prog, err := NewCacheProg(backend, lockingGroup, cacheDir, debug, printStats, compression, readOnly, statsDir, backendFallback)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating cache program: %v\n", err)
		os.Exit(1)
	}
	if err := prog.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "Error running cache program: %v\n", err)
		os.Exit(1)
	}
}

func runClear() {
	// Create backend
	backend, err := createBackend()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating cache backend: %v\n", err)
		os.Exit(1)
	}
	defer backend.Close()

	// Clear the backend (remote storage)
	if err := backend.Clear(); err != nil {
		fmt.Fprintf(os.Stderr, "Error clearing backend cache: %v\n", err)
		os.Exit(1)
	}

	// Clear the local cache directory
	if err := clearLocalCache(cacheDir); err != nil {
		fmt.Fprintf(os.Stderr, "Error clearing local cache: %v\n", err)
		os.Exit(1)
	}

	fmt.Fprintf(os.Stdout, "Cache cleared successfully\n")
}

// clearLocalCache removes all entries from the local cache directory.
func clearLocalCache(cacheDir string) error {
	// Remove the entire directory and recreate it
	// os.RemoveAll is idempotent - it doesn't error if path doesn't exist
	if err := os.RemoveAll(cacheDir); err != nil {
		return fmt.Errorf("failed to remove cache directory: %w", err)
	}

	// Recreate the directory
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		return fmt.Errorf("failed to recreate cache directory: %w", err)
	}

	return nil
}

func createBackend() (backends.Backend, error) {
	if backendTimeout < 0 {
		return nil, fmt.Errorf("backend timeout must be non-negative, got %v", backendTimeout)
	}

	backendType = strings.ToLower(backendType)

	var backend backends.Backend
	var err error

	switch backendType {
	case "disk":
		// Use no-op backend - local caching is handled by server.go
		backend = backends.NewNoop()

	case "s3":
		if s3Bucket == "" {
			return nil, fmt.Errorf("S3 bucket is required for S3 backend (set via -s3-bucket flag or S3_BUCKET env var)")
		}

		awsCfg, cfgErr := resolveS3Config()
		if cfgErr != nil {
			return nil, cfgErr
		}
		backend, err = backends.NewS3(s3Bucket, s3Prefix, awsCfg)

	case "gcs":
		if gcsBucket == "" {
			return nil, fmt.Errorf("GCS bucket is required for GCS backend (set via -gcs-bucket flag or GCS_BUCKET env var)")
		}

		backend, err = backends.NewGCS(gcsBucket, gcsPrefix, backends.GCSConfig{
			Timeout: backendTimeout,
		})

	case "azblob":
		if azblobContainer == "" {
			return nil, fmt.Errorf("Azure container is required for azblob backend (set via -azblob-container flag or AZBLOB_CONTAINER env var)")
		}

		cfg := resolveAzBlobConfig()
		backend, err = backends.NewAzBlob(azblobContainer, azblobPrefix, cfg)

	default:
		return nil, fmt.Errorf("unknown backend type: %s (supported: disk, s3, gcs, azblob)", backendType)
	}

	logLevel := slog.LevelInfo
	if debug {
		logLevel = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: logLevel,
	}))

	if err != nil {
		// backendFallback is only set by the server command, so clear commands still fail here.
		if !backendFallback {
			return nil, err
		}
		logger.Warn("backend unavailable at startup, using only the local cache for this build", "backend", backendType, "error", err)
		backend = backends.NewNoop()
		if debug {
			backend = backends.NewDebug(backend)
		}
		return backend, nil
	}

	// Wrap with error backend if error rate is configured
	if errorRate > 0 {
		backend = backends.NewError(backend, errorRate)
		fmt.Fprintf(os.Stderr, "[INFO] Error injection enabled with rate: %.2f%%\n", errorRate*100)
	}

	// Wrap with async backend if enabled
	if asyncBackend {
		backend = backends.NewAsyncBackendWriter(backend, logger)
		if debug {
			fmt.Fprintf(os.Stderr, "[INFO] Async backend writer enabled\n")
		}
	}

	// Wrap with debug backend if debug mode is enabled
	if debug {
		backend = backends.NewDebug(backend)
	}

	return backend, nil
}

// resolveS3Config reads AWS configuration from environment variables using the
// GOBUILDCACHE_ prefix convention, falling back to standard AWS env vars.
// Using GOBUILDCACHE_-prefixed vars (e.g., GOBUILDCACHE_AWS_REGION instead of
// AWS_REGION) allows users to provide AWS config to gobuildcache without those
// values being inherited by other processes in the same environment, such as
// test binaries spawned by go test.
func resolveS3Config() (backends.S3Config, error) {
	cfg := backends.S3Config{
		Region:          getEnvWithPrefix("AWS_REGION", ""),
		AccessKeyID:     getEnvWithPrefix("AWS_ACCESS_KEY_ID", ""),
		SecretAccessKey: getEnvWithPrefix("AWS_SECRET_ACCESS_KEY", ""),
		SessionToken:    getEnvWithPrefix("AWS_SESSION_TOKEN", ""),
		UsePathStyle:    getEnvBoolWithPrefix("AWS_S3_USE_PATH_STYLE", false),
		Timeout:         backendTimeout,
	}

	// Validate that credentials are either both set or both unset.
	if cfg.AccessKeyID != "" && cfg.SecretAccessKey == "" {
		return backends.S3Config{}, fmt.Errorf("GOBUILDCACHE_AWS_ACCESS_KEY_ID (or AWS_ACCESS_KEY_ID) is set but GOBUILDCACHE_AWS_SECRET_ACCESS_KEY (or AWS_SECRET_ACCESS_KEY) is not; both must be provided together")
	}
	if cfg.AccessKeyID == "" && cfg.SecretAccessKey != "" {
		return backends.S3Config{}, fmt.Errorf("GOBUILDCACHE_AWS_SECRET_ACCESS_KEY (or AWS_SECRET_ACCESS_KEY) is set but GOBUILDCACHE_AWS_ACCESS_KEY_ID (or AWS_ACCESS_KEY_ID) is not; both must be provided together")
	}

	return cfg, nil
}

// resolveAzBlobConfig reads Azure configuration from environment variables using the
// GOBUILDCACHE_ prefix convention, falling back to standard Azure env vars. If a
// Precedence follows Microsoft's recommendation: DefaultAzureCredential > SAS token > connection string
func resolveAzBlobConfig() backends.AzBlobConfig {
	return backends.AzBlobConfig{
		Account:          getEnvWithPrefix("AZURE_ACCOUNT", ""),
		ConnectionString: getEnvWithPrefix("AZURE_STORAGE_CONNECTION_STRING", ""),
		SASToken:         getEnvWithPrefix("AZURE_SAS_TOKEN", ""),
		Timeout:          backendTimeout,
	}
}

func createLockingGroup() (locking.Group, error) {
	lockingType = strings.ToLower(lockingType)

	switch lockingType {
	case "memory", "":
		// Default: in-memory singleflight
		return locking.NewMemLock(), nil

	case "fslock", "fs":
		// Filesystem-backed deduplication
		group, err := locking.NewFlockGroup(lockDir, lockTimeout)
		if err != nil {
			return nil, fmt.Errorf("failed to create fslock group: %w", err)
		}
		return group, nil

	case "noop":
		// No deduplication (useful for testing)
		return locking.NewNoOpGroup(), nil

	default:
		return nil, fmt.Errorf("unknown locking type: %s (supported: memory, fslock, noop)", lockingType)
	}
}

// getEnv gets an environment variable or returns a default value.
func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// getEnvWithPrefix gets an environment variable, checking for GOBUILDCACHE_ prefix first.
// This allows users to use either GOBUILDCACHE_<KEY> or <KEY> for configuration.
// The prefixed version takes precedence if set.
func getEnvWithPrefix(key, defaultValue string) string {
	// Check for GOBUILDCACHE_ prefixed version first
	if value := os.Getenv("GOBUILDCACHE_" + key); value != "" {
		return value
	}
	// Fall back to unprefixed version
	return getEnv(key, defaultValue)
}

// getEnvBool gets a boolean environment variable or returns a default value.
// Accepts: true, false, 1, 0, yes, no (case insensitive).
func getEnvBool(key string, defaultValue bool) bool {
	value := strings.ToLower(os.Getenv(key))
	if value == "" {
		return defaultValue
	}
	return value == "true" || value == "1" || value == "yes"
}

// getEnvBoolWithPrefix gets a boolean environment variable, checking for GOBUILDCACHE_ prefix first.
// This allows users to use either GOBUILDCACHE_<KEY> or <KEY> for configuration.
// The prefixed version takes precedence if set, but falls back to unprefixed if the prefixed value is invalid.
func getEnvBoolWithPrefix(key string, defaultValue bool) bool {
	prefixedKey := "GOBUILDCACHE_" + key
	if value := strings.ToLower(os.Getenv(prefixedKey)); value != "" {
		if value == "true" || value == "1" || value == "yes" {
			return true
		}
		if value == "false" || value == "0" || value == "no" {
			return false
		}
		// Invalid prefixed value, fall through to unprefixed
	}
	return getEnvBool(key, defaultValue)
}

// getEnvFloat gets a float64 environment variable or returns a default value.
func getEnvFloat(key string, defaultValue float64) float64 {
	value := os.Getenv(key)
	if value == "" {
		return defaultValue
	}
	var f float64
	if _, err := fmt.Sscanf(value, "%f", &f); err != nil {
		return defaultValue
	}
	return f
}

// getEnvFloatWithPrefix gets a float64 environment variable, checking for GOBUILDCACHE_ prefix first.
// This allows users to use either GOBUILDCACHE_<KEY> or <KEY> for configuration.
// The prefixed version takes precedence if set, but falls back to unprefixed if the prefixed value is invalid.
func getEnvFloatWithPrefix(key string, defaultValue float64) float64 {
	prefixedKey := "GOBUILDCACHE_" + key
	if value := os.Getenv(prefixedKey); value != "" {
		var f float64
		if _, err := fmt.Sscanf(value, "%f", &f); err == nil {
			return f
		}
		// Invalid prefixed value, fall through to unprefixed
	}
	return getEnvFloat(key, defaultValue)
}

// getEnvDuration gets a time.Duration environment variable (e.g. "10s") or returns a default value.
func getEnvDuration(key string, defaultValue time.Duration) time.Duration {
	value := os.Getenv(key)
	if value == "" {
		return defaultValue
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return defaultValue
	}
	return d
}

// getEnvDurationWithPrefix gets a time.Duration environment variable, checking for GOBUILDCACHE_ prefix first.
// This allows users to use either GOBUILDCACHE_<KEY> or <KEY> for configuration.
// The prefixed version takes precedence if set, but falls back to unprefixed if the prefixed value is invalid.
func getEnvDurationWithPrefix(key string, defaultValue time.Duration) time.Duration {
	if value := os.Getenv("GOBUILDCACHE_" + key); value != "" {
		if d, err := time.ParseDuration(value); err == nil {
			return d
		}
		// Invalid prefixed value, fall through to unprefixed
	}
	return getEnvDuration(key, defaultValue)
}
