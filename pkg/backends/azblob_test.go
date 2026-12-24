package backends

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
)

func TestNewAzBlobRejectsInvalidAccessTokenConfig(t *testing.T) {
	tests := []struct {
		name    string
		cfg     AzBlobConfig
		wantErr string
	}{
		{
			name:    "access token without an account",
			cfg:     AzBlobConfig{AccessToken: "token"},
			wantErr: "access token auth requires AZURE_ACCOUNT",
		},
		{
			name:    "access token and SAS token",
			cfg:     AzBlobConfig{Account: "account", AccessToken: "token", SASToken: "sas"},
			wantErr: "set either AZURE_ACCESS_TOKEN or AZURE_SAS_TOKEN, not both",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewAzBlob("container", "", tt.cfg)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("NewAzBlob() error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

type recordingTransport struct {
	authorization []string
}

func (r *recordingTransport) Do(req *http.Request) (*http.Response, error) {
	r.authorization = append(r.authorization, req.Header.Get("Authorization"))
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
}

func TestStaticTokenCredentialAuthorizesEveryRequest(t *testing.T) {
	transport := &recordingTransport{}
	client, err := azblob.NewClient("https://account.blob.core.windows.net/", staticTokenCredential{token: "token"},
		&azblob.ClientOptions{ClientOptions: policy.ClientOptions{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if _, err := client.ServiceClient().NewContainerClient("container").GetProperties(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
	}

	if got := strings.Join(transport.authorization, ","); got != "Bearer token,Bearer token" {
		t.Errorf("Authorization headers = %q, want the token on both requests", got)
	}
}
