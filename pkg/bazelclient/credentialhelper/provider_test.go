package credentialhelper_test

import (
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"bonanza.build/pkg/bazelclient/credentialhelper"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/stretchr/testify/require"
)

// writeHelper creates a credential helper that returns a fixed
// response, and records how often it was invoked.
func writeHelper(t *testing.T, directory, name, response string) (string, string) {
	helper := filepath.Join(directory, name)
	counter := filepath.Join(directory, name+".count")
	require.NoError(t, os.WriteFile(helper, []byte(`#!/bin/sh
[ "$1" = get ] || exit 1
cat > /dev/null
echo x >> "`+counter+`"
echo '`+response+`'
`), 0o755))
	return helper, counter
}

// newProvider creates a Provider with Bazel's default timeout and
// cache duration.
func newProvider(t *testing.T, values []string, workspacePath string) (*credentialhelper.Provider, error) {
	return credentialhelper.NewProviderFromFlags(values, 10*time.Second, 30*time.Minute, workspacePath, clock.SystemClock)
}

func invocations(t *testing.T, counter string) int {
	data, err := os.ReadFile(counter)
	if os.IsNotExist(err) {
		return 0
	}
	require.NoError(t, err)
	return len(data) / 2
}

func TestProvider(t *testing.T) {
	directory := t.TempDir()
	exactHelper, _ := writeHelper(t, directory, "exact", `{"headers":{"Authorization":["Bearer exact"]}}`)
	wildcardHelper, _ := writeHelper(t, directory, "wildcard", `{"headers":{"Authorization":["Bearer wildcard"]}}`)
	defaultHelper, _ := writeHelper(t, directory, "default", `{"headers":{"Authorization":["Bearer default"]}}`)

	provider, err := newProvider(
		t,
		[]string{
			"credentials.example.com=" + exactHelper,
			"*.example.com=" + wildcardHelper,
			defaultHelper,
		},
		directory,
	)
	require.NoError(t, err)

	for uri, expected := range map[string]string{
		// Exact matches take precedence over wildcards.
		"grpcs://credentials.example.com:8443": "Bearer exact",
		// Wildcards match subdomains, and the domain itself.
		"grpcs://a.b.example.com": "Bearer wildcard",
		"grpcs://example.com":     "Bearer wildcard",
		// Anything else uses the default helper.
		"grpcs://example.org": "Bearer default",
		"unix:///tmp/socket":  "Bearer default",
	} {
		u, err := url.Parse(uri)
		require.NoError(t, err)
		headers, err := provider.GetHeaders(t.Context(), u)
		require.NoError(t, err, uri)
		require.Equal(t, map[string][]string{"Authorization": {expected}}, headers, uri)
	}
}

func TestProviderNoHelper(t *testing.T) {
	provider, err := newProvider(t, nil, t.TempDir())
	require.NoError(t, err)
	headers, err := provider.GetHeaders(t.Context(), &url.URL{Scheme: "grpcs", Host: "example.com"})
	require.NoError(t, err)
	require.Empty(t, headers)
}

func TestProviderCaching(t *testing.T) {
	directory := t.TempDir()
	uri := &url.URL{Scheme: "grpcs", Host: "example.com"}

	t.Run("UntilExpiration", func(t *testing.T) {
		expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		helper, counter := writeHelper(t, directory, "expiring", `{"headers":{"Authorization":["Bearer token"]},"expires":"`+expires+`"}`)
		provider, err := newProvider(t, []string{helper}, directory)
		require.NoError(t, err)
		for range 3 {
			_, err := provider.GetHeaders(t.Context(), uri)
			require.NoError(t, err)
		}
		require.Equal(t, 1, invocations(t, counter))
	})

	t.Run("BeyondCacheDuration", func(t *testing.T) {
		// Like in Bazel, the cache duration only applies if
		// the helper returns no expiration time.
		expires := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
		helper, counter := writeHelper(t, directory, "longlived", `{"headers":{"Authorization":["Bearer token"]},"expires":"`+expires+`"}`)
		provider, err := credentialhelper.NewProviderFromFlags([]string{helper}, 10*time.Second, 0, directory, clock.SystemClock)
		require.NoError(t, err)
		for range 3 {
			_, err := provider.GetHeaders(t.Context(), uri)
			require.NoError(t, err)
		}
		require.Equal(t, 1, invocations(t, counter))
	})

	t.Run("CacheDuration", func(t *testing.T) {
		// Without an expiration time, credentials are cached
		// for the cache duration, which is zero here.
		helper, counter := writeHelper(t, directory, "noexpiry", `{"headers":{"Authorization":["Bearer token"]}}`)
		provider, err := credentialhelper.NewProviderFromFlags([]string{helper}, 10*time.Second, 0, directory, clock.SystemClock)
		require.NoError(t, err)
		for range 3 {
			_, err := provider.GetHeaders(t.Context(), uri)
			require.NoError(t, err)
		}
		require.Equal(t, 3, invocations(t, counter))
	})

	t.Run("Expired", func(t *testing.T) {
		// Credentials that have already expired are obtained
		// again for every request.
		helper, counter := writeHelper(t, directory, "expired", `{"headers":{"Authorization":["Bearer token"]},"expires":"2000-01-01T00:00:00Z"}`)
		provider, err := newProvider(t, []string{helper}, directory)
		require.NoError(t, err)
		for range 3 {
			_, err := provider.GetHeaders(t.Context(), uri)
			require.NoError(t, err)
		}
		require.Equal(t, 3, invocations(t, counter))
	})
}

func TestProviderFailingHelper(t *testing.T) {
	directory := t.TempDir()
	helper := filepath.Join(directory, "failing")
	require.NoError(t, os.WriteFile(helper, []byte("#!/bin/sh\necho 'no token available' >&2\nexit 1\n"), 0o755))
	provider, err := newProvider(t, []string{helper}, directory)
	require.NoError(t, err)
	_, err = provider.GetHeaders(t.Context(), &url.URL{Scheme: "grpcs", Host: "example.com"})
	require.ErrorContains(t, err, "no token available")
}

func TestNewProviderFromFlagsWorkspace(t *testing.T) {
	directory := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(directory, "tools"), 0o755))
	writeHelper(t, filepath.Join(directory, "tools"), "helper", `{"headers":{"X-Workspace":["yes"]}}`)
	provider, err := newProvider(t, []string{"%workspace%/tools/helper"}, directory)
	require.NoError(t, err)
	headers, err := provider.GetHeaders(t.Context(), &url.URL{Scheme: "grpcs", Host: "example.com"})
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"X-Workspace": {"yes"}}, headers)
}

func TestProviderTimeout(t *testing.T) {
	directory := t.TempDir()
	helper := filepath.Join(directory, "slow")
	require.NoError(t, os.WriteFile(helper, []byte("#!/bin/sh\nexec sleep 10\n"), 0o755))
	provider, err := credentialhelper.NewProviderFromFlags([]string{helper}, 100*time.Millisecond, 30*time.Minute, directory, clock.SystemClock)
	require.NoError(t, err)
	_, err = provider.GetHeaders(t.Context(), &url.URL{Scheme: "grpcs", Host: "example.com"})
	require.Error(t, err)
}

func TestParseDuration(t *testing.T) {
	for value, expected := range map[string]time.Duration{
		"0":     0,
		"10s":   10 * time.Second,
		"30m":   30 * time.Minute,
		"2h":    2 * time.Hour,
		"1d":    24 * time.Hour,
		"500ms": 500 * time.Millisecond,
		"7ns":   7,
	} {
		d, err := credentialhelper.ParseDuration(value)
		require.NoError(t, err, value)
		require.Equal(t, expected, d, value)
	}
	// Like in Bazel, only a single unit is accepted.
	for _, value := range []string{"", "10", "1h30m", "-1s", "1.5s", "10 s"} {
		_, err := credentialhelper.ParseDuration(value)
		require.Error(t, err, value)
	}
}
