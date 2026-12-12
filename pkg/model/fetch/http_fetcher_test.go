package fetch_test

import (
	"context"
	"net/http"
	"syscall"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/model/fetch"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"
)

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
			body, _, err := fetch.NewHTTPFetcher(client).Fetch(context.Background(), "https://example.org/archive", headers)
			if body != nil {
				body.Close()
			}
			if calls != tc.wantCalls || (err != nil) != tc.wantErr {
				t.Fatalf("got %d requests and error %v", calls, err)
			}
		})
	}
}
