package credentials_test

import (
	"net/http"
	"testing"

	"bonanza.build/pkg/credentials"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestParseNetrc(t *testing.T) {
	t.Run("Empty", func(t *testing.T) {
		headers, err := credentials.ParseNetrc(nil)
		require.NoError(t, err)
		require.Empty(t, headers)
	})

	t.Run("Entries", func(t *testing.T) {
		headers, err := credentials.ParseNetrc([]byte(`
machine example.com login alice password secret
machine git.example.com
  login bob
  account ignored
  password hunter2

macdef init
cd /pub
machine skipped.example.com login eve password inside-macro

default login anonymous password anonymous
`))
		require.NoError(t, err)
		require.Equal(t, map[string]http.Header{
			"example.com": {
				"Authorization": {"Basic YWxpY2U6c2VjcmV0"},
			},
			"git.example.com": {
				"Authorization": {"Basic Ym9iOmh1bnRlcjI="},
			},
		}, headers)
	})

	t.Run("MachineWithoutHost", func(t *testing.T) {
		_, err := credentials.ParseNetrc([]byte("machine"))
		require.Equal(t, status.Error(codes.InvalidArgument, "Keyword \"machine\" is not followed by a host name"), err)
	})

	t.Run("UnknownKeyword", func(t *testing.T) {
		_, err := credentials.ParseNetrc([]byte("machine example.com user alice"))
		require.Equal(t, status.Error(codes.InvalidArgument, "Unknown keyword \"user\""), err)
	})
}
