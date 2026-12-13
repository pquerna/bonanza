package fetch_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"syscall"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/model/fetch"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"

	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// credentialSourceFunc is a CredentialSource that calls a function.
type credentialSourceFunc func(url *url.URL) (http.Header, error)

func (f credentialSourceFunc) GetCredentials(ctx context.Context, url *url.URL) (http.Header, error) {
	return f(url)
}

func TestHTTPFetcherCredentials(t *testing.T) {
	// The mirror redirects to a second server. Each of them only
	// serves requests carrying its own credentials.
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer target-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte("Hello"))
	}))
	defer target.Close()
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mirror-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, target.URL+"/file", http.StatusFound)
	}))
	defer mirror.Close()

	mirrorURL, err := url.Parse(mirror.URL)
	require.NoError(t, err)
	targetURL, err := url.Parse(target.URL)
	require.NoError(t, err)

	fetcher := fetch.NewHTTPFetcher(&http.Client{})
	noHeaders := protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView]{}

	t.Run("NoCredentials", func(t *testing.T) {
		_, _, err := fetcher.Fetch(context.Background(), mirror.URL+"/file", noHeaders, nil)
		require.Equal(t, status.Error(codes.Internal, "Received unexpected HTTP response \"401 Unauthorized\""), err)
	})

	t.Run("CredentialsPerHost", func(t *testing.T) {
		var requestedHosts []string
		body, _, err := fetcher.Fetch(
			context.Background(),
			mirror.URL+"/file",
			noHeaders,
			credentialSourceFunc(func(url *url.URL) (http.Header, error) {
				requestedHosts = append(requestedHosts, url.Host)
				switch url.Host {
				case mirrorURL.Host:
					return http.Header{"Authorization": {"Bearer mirror-token"}}, nil
				case targetURL.Host:
					return http.Header{"Authorization": {"Bearer target-token"}}, nil
				default:
					return nil, nil
				}
			}),
		)
		require.NoError(t, err)
		data, err := io.ReadAll(body)
		require.NoError(t, err)
		require.NoError(t, body.Close())
		require.Equal(t, "Hello", string(data))
		require.Equal(t, []string{mirrorURL.Host, targetURL.Host}, requestedHosts)
	})

	t.Run("CredentialsUnavailable", func(t *testing.T) {
		// Errors obtaining credentials should be propagated
		// with their original code.
		_, _, err := fetcher.Fetch(
			context.Background(),
			mirror.URL+"/file",
			noHeaders,
			credentialSourceFunc(func(url *url.URL) (http.Header, error) {
				return nil, status.Error(codes.PermissionDenied, "Worker is not permitted to receive credentials")
			}),
		)
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.Contains(t, err.Error(), "Failed to obtain credentials for \""+mirror.URL+"/file\"")
	})
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestFetchConnectionFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failures  []error
		wantCalls int
		wantErr   bool
	}{
		{"reset", []error{syscall.ECONNRESET}, 2, false},
		{"broken pipe", []error{syscall.EPIPE}, 2, false},
		{"persistent reset", []error{syscall.ECONNRESET, syscall.ECONNRESET}, 2, true},
		{"other failure", []error{syscall.ECONNREFUSED}, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls <= len(tc.failures) {
					return nil, tc.failures[calls-1]
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})}
			var headers protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView]
			body, _, err := fetch.NewHTTPFetcher(client).Fetch(context.Background(), "https://example.org/archive", headers, nil)
			if body != nil {
				body.Close()
			}
			if calls != tc.wantCalls || (err != nil) != tc.wantErr {
				t.Fatalf("got %d requests and error %v", calls, err)
			}
		})
	}
}
