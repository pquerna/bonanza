package fetch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"syscall"

	"bonanza.build/pkg/encoding/protorecord"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type httpFetcher struct {
	client *http.Client
}

// NewHTTPFetcher creates a Fetcher that is capable of fetching files
// via HTTP and HTTPS.
func NewHTTPFetcher(client *http.Client) Fetcher {
	return &httpFetcher{
		client: client,
	}
}

func (f *httpFetcher) Fetch(ctx context.Context, url string, headers protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView], credentials CredentialSource) (io.ReadCloser, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, util.StatusWrapWithCode(err, codes.InvalidArgument, "Failed to create HTTP request")
	}
	for entry := range headers.Values() {
		req.Header.Set(entry.GetName(), entry.GetValue())
	}

	client := f.client
	if credentials != nil {
		// Obtain credentials for each request that is sent,
		// including requests that follow redirects, as each of
		// them may be sent to a different host.
		clientWithCredentials := *f.client
		clientWithCredentials.Transport = &credentialAddingRoundTripper{
			base:        f.client.Transport,
			credentials: credentials,
		}
		client = &clientWithCredentials
	}
	resp, err := client.Do(req)
	// A peer may close an idle connection as we reuse it. Retry the
	// bodyless GET once, before returning any bytes to the caller.
	if ctx.Err() == nil && (errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)) {
		resp, err = client.Do(req.Clone(ctx))
	}
	if err != nil {
		var credentialsErr credentialsError
		if errors.As(err, &credentialsErr) {
			return nil, 0, util.StatusWrapf(credentialsErr.err, "Failed to obtain credentials for %#v", credentialsErr.url)
		}
		return nil, 0, util.StatusWrapfWithCode(err, codes.Internal, "Failed to download file %#v", url)
	}

	switch resp.StatusCode {
	case http.StatusOK:
		return resp.Body, resp.ContentLength, nil
	case http.StatusNotFound:
		return nil, 0, status.Error(codes.NotFound, "File not found")
	default:
		return nil, 0, status.Errorf(codes.Internal, "Received unexpected HTTP response %#v", resp.Status)
	}
}

// credentialsError is returned by credentialAddingRoundTripper if
// credentials cannot be obtained. It allows the error to be
// distinguished from transport errors, so that its code is preserved.
type credentialsError struct {
	url string
	err error
}

func (e credentialsError) Error() string {
	return e.err.Error()
}

// credentialAddingRoundTripper adds credentials to each request that
// is sent through it.
type credentialAddingRoundTripper struct {
	base        http.RoundTripper
	credentials CredentialSource
}

func (rt *credentialAddingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	headers, err := rt.credentials.GetCredentials(req.Context(), req.URL)
	if err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, credentialsError{url: req.URL.String(), err: err}
	}
	if len(headers) > 0 {
		// Round trippers may not modify the request they are
		// provided, so add the headers to a copy.
		req = req.Clone(req.Context())
		for name, values := range headers {
			req.Header[http.CanonicalHeaderKey(name)] = values
		}
	}
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}
