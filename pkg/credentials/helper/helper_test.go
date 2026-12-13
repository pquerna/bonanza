package helper_test

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"bonanza.build/pkg/credentials/helper"

	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeGetter returns a CredentialsGetter that expects to be called for
// a single URI, returning fixed results.
func fakeGetter(t *testing.T, expectedURI string, headers http.Header, expires time.Time, err error) helper.CredentialsGetter {
	return func(ctx context.Context, uri string) (http.Header, time.Time, error) {
		require.Equal(t, expectedURI, uri)
		return headers, expires, err
	}
}

// unusedGetter returns a CredentialsGetter that should not be called.
func unusedGetter(t *testing.T) helper.CredentialsGetter {
	return func(ctx context.Context, uri string) (http.Header, time.Time, error) {
		t.Fatalf("Unexpected request for credentials for %#v", uri)
		return nil, time.Time{}, nil
	}
}

func run(programName string, args []string, stdin string, getCredentials helper.CredentialsGetter) (int, string, string) {
	var stdout, stderr bytes.Buffer
	exitCode := helper.Run(context.Background(), programName, args, strings.NewReader(stdin), &stdout, &stderr, getCredentials)
	return exitCode, stdout.String(), stderr.String()
}

var (
	// "Basic" credentials of user "aladdin" with password
	// "open:sesame". Passwords may contain colons, while usernames
	// may not.
	basicHeaders  = http.Header{"Authorization": []string{"Basic YWxhZGRpbjpvcGVuOnNlc2FtZQ=="}}
	bearerHeaders = http.Header{"Authorization": []string{"Bearer dG9rZW4="}}
	expires       = time.Unix(1800000000, 0)

	errRefusedHost  = status.Error(codes.PermissionDenied, "Command is not permitted to obtain credentials for host \"example.org\"")
	errExpiredGrant = status.Error(codes.Unauthenticated, "Failed to obtain credentials for host \"example.com\" from the credential service: Grant is unknown or has expired")
	errService      = status.Error(codes.Unavailable, "Failed to obtain credentials for host \"example.com\" from the credential service: connection refused")
)

func TestBazel(t *testing.T) {
	const programName = "/some/path/bonanza_credential_helper"

	t.Run("NoCommand", func(t *testing.T) {
		exitCode, stdout, stderr := run(programName, nil, "", unusedGetter(t))
		require.Equal(t, 1, exitCode)
		require.Empty(t, stdout)
		require.Equal(t, "bonanza_credential_helper: usage: bonanza_credential_helper get < request.json, or bonanza_credential_helper git <get|store|erase>\n", stderr)
	})

	t.Run("UnknownCommand", func(t *testing.T) {
		exitCode, stdout, _ := run(programName, []string{"store"}, "", unusedGetter(t))
		require.Equal(t, 1, exitCode)
		require.Empty(t, stdout)
	})

	t.Run("InvalidRequest", func(t *testing.T) {
		exitCode, stdout, stderr := run(programName, []string{"get"}, "not json", unusedGetter(t))
		require.Equal(t, 1, exitCode)
		require.Empty(t, stdout)
		require.Contains(t, stderr, "invalid request")

		exitCode, stdout, stderr = run(programName, []string{"get"}, "{}", unusedGetter(t))
		require.Equal(t, 1, exitCode)
		require.Empty(t, stdout)
		require.Equal(t, "bonanza_credential_helper: invalid request: no \"uri\" provided\n", stderr)
	})

	t.Run("Basic", func(t *testing.T) {
		// Headers are passed through as is, regardless of the
		// authentication scheme. Additional properties in the
		// request should be ignored.
		exitCode, stdout, stderr := run(
			programName,
			[]string{"get"},
			`{"uri": "https://example.com/a/b?c", "unknown": 5}`,
			fakeGetter(t, "https://example.com/a/b?c", basicHeaders, expires, nil),
		)
		require.Equal(t, 0, exitCode)
		require.JSONEq(t, `{"headers": {"Authorization": ["Basic YWxhZGRpbjpvcGVuOnNlc2FtZQ=="]}, "expires": "2027-01-15T08:00:00Z"}`, stdout)
		require.Empty(t, stderr)
	})

	t.Run("Bearer", func(t *testing.T) {
		exitCode, stdout, stderr := run(
			programName,
			[]string{"get"},
			`{"uri": "https://example.com/"}`,
			fakeGetter(t, "https://example.com/", bearerHeaders, time.Time{}, nil),
		)
		require.Equal(t, 0, exitCode)
		require.JSONEq(t, `{"headers": {"Authorization": ["Bearer dG9rZW4="]}}`, stdout)
		require.Empty(t, stderr)
	})

	t.Run("MultipleHeaders", func(t *testing.T) {
		exitCode, stdout, stderr := run(
			programName,
			[]string{"get"},
			`{"uri": "https://example.com/"}`,
			fakeGetter(t, "https://example.com/", http.Header{
				"X-Custom-Auth-Type":  []string{"proprietary-auth"},
				"X-Custom-Auth-Token": []string{"a", "b"},
			}, time.Time{}, nil),
		)
		require.Equal(t, 0, exitCode)
		require.JSONEq(t, `{"headers": {"X-Custom-Auth-Type": ["proprietary-auth"], "X-Custom-Auth-Token": ["a", "b"]}}`, stdout)
		require.Empty(t, stderr)
	})

	t.Run("NoCredentials", func(t *testing.T) {
		// "Empty response indicating that no credentials are
		// needed."
		exitCode, stdout, stderr := run(
			programName,
			[]string{"get"},
			`{"uri": "https://example.com/"}`,
			fakeGetter(t, "https://example.com/", nil, expires, nil),
		)
		require.Equal(t, 0, exitCode)
		require.JSONEq(t, `{"headers": {}, "expires": "2027-01-15T08:00:00Z"}`, stdout)
		require.Empty(t, stderr)
	})

	t.Run("RefusedHost", func(t *testing.T) {
		exitCode, stdout, stderr := run(
			programName,
			[]string{"get"},
			`{"uri": "https://example.org/"}`,
			fakeGetter(t, "https://example.org/", nil, time.Time{}, errRefusedHost),
		)
		require.Equal(t, 1, exitCode)
		require.Empty(t, stdout)
		require.Equal(t, "bonanza_credential_helper: failed to obtain credentials for \"https://example.org/\": Command is not permitted to obtain credentials for host \"example.org\"\n", stderr)
	})

	t.Run("ExpiredGrant", func(t *testing.T) {
		exitCode, stdout, stderr := run(
			programName,
			[]string{"get"},
			`{"uri": "https://example.com/"}`,
			fakeGetter(t, "https://example.com/", nil, time.Time{}, errExpiredGrant),
		)
		require.Equal(t, 1, exitCode)
		require.Empty(t, stdout)
		require.Equal(t, "bonanza_credential_helper: failed to obtain credentials for \"https://example.com/\": Failed to obtain credentials for host \"example.com\" from the credential service: Grant is unknown or has expired\n", stderr)
	})

	t.Run("ServiceError", func(t *testing.T) {
		exitCode, stdout, stderr := run(
			programName,
			[]string{"get"},
			`{"uri": "https://example.com/"}`,
			fakeGetter(t, "https://example.com/", nil, time.Time{}, errService),
		)
		require.Equal(t, 1, exitCode)
		require.Empty(t, stdout)
		require.Contains(t, stderr, "connection refused")
	})
}

func TestGit(t *testing.T) {
	const programName = "bonanza_credential_helper"

	// What Git 2.46 and later provide for
	// https://example.com/repo.git, and what older versions do.
	const (
		inputWithCapability    = "capability[]=authtype\ncapability[]=state\nprotocol=https\nhost=example.com\nwwwauth[]=Basic realm=\"example\"\n\n"
		inputWithoutCapability = "protocol=https\nhost=example.com\n"
	)

	t.Run("NoOperation", func(t *testing.T) {
		exitCode, stdout, stderr := run(programName, []string{"git"}, "", unusedGetter(t))
		require.Equal(t, 1, exitCode)
		require.Empty(t, stdout)
		require.NotEmpty(t, stderr)
	})

	t.Run("StoreAndErase", func(t *testing.T) {
		// Git calls these after credentials were accepted or
		// rejected by the server. They should be ignored,
		// just like any operations added in the future.
		for _, operation := range []string{"store", "erase", "future"} {
			exitCode, stdout, stderr := run(
				programName,
				[]string{"git", operation},
				"protocol=https\nhost=example.com\nusername=aladdin\npassword=open:sesame\n",
				unusedGetter(t),
			)
			require.Equal(t, 0, exitCode)
			require.Empty(t, stdout)
			require.Empty(t, stderr)
		}
	})

	t.Run("Capability", func(t *testing.T) {
		exitCode, stdout, stderr := run(programName, []string{"git", "capability"}, "", unusedGetter(t))
		require.Equal(t, 0, exitCode)
		require.Equal(t, "version 0\ncapability authtype\n", stdout)
		require.Empty(t, stderr)
	})

	t.Run("BasicWithCapability", func(t *testing.T) {
		// "Basic" credentials are always provided as a
		// username and password, as all versions of Git
		// support these.
		exitCode, stdout, stderr := run(
			programName,
			[]string{"git", "get"},
			inputWithCapability,
			fakeGetter(t, "https://example.com/", basicHeaders, expires, nil),
		)
		require.Equal(t, 0, exitCode)
		require.Equal(t, "username=aladdin\npassword=open:sesame\npassword_expiry_utc=1800000000\n", stdout)
		require.Empty(t, stderr)
	})

	t.Run("BasicWithoutCapability", func(t *testing.T) {
		exitCode, stdout, stderr := run(
			programName,
			[]string{"git", "get"},
			inputWithoutCapability,
			fakeGetter(t, "https://example.com/", basicHeaders, time.Time{}, nil),
		)
		require.Equal(t, 0, exitCode)
		require.Equal(t, "username=aladdin\npassword=open:sesame\n", stdout)
		require.Empty(t, stderr)
	})

	t.Run("BearerWithCapability", func(t *testing.T) {
		exitCode, stdout, stderr := run(
			programName,
			[]string{"git", "get"},
			inputWithCapability,
			fakeGetter(t, "https://example.com/", bearerHeaders, expires, nil),
		)
		require.Equal(t, 0, exitCode)
		require.Equal(t, "capability[]=authtype\nauthtype=Bearer\ncredential=dG9rZW4=\nephemeral=true\n", stdout)
		require.Empty(t, stderr)
	})

	t.Run("BearerWithoutCapability", func(t *testing.T) {
		// Versions of Git before 2.46 can only be given a
		// username and password, which they send using the
		// "Basic" scheme.
		exitCode, stdout, stderr := run(
			programName,
			[]string{"git", "get"},
			inputWithoutCapability,
			fakeGetter(t, "https://example.com/", bearerHeaders, expires, nil),
		)
		require.Equal(t, 1, exitCode)
		require.Empty(t, stdout)
		require.Equal(t, "bonanza_credential_helper: the credentials for \"https://example.com/\" use the \"Bearer\" authentication scheme, while this version of Git only supports \"Basic\"; Git 2.46 or later is required\n", stderr)
	})

	t.Run("PortAndPath", func(t *testing.T) {
		// The host includes the port number. The path is only
		// provided if credential.useHttpPath is set.
		exitCode, stdout, stderr := run(
			programName,
			[]string{"git", "get"},
			"protocol=http\nhost=localhost:8080\npath=some/repo.git\n",
			fakeGetter(t, "http://localhost:8080/some/repo.git", basicHeaders, time.Time{}, nil),
		)
		require.Equal(t, 0, exitCode)
		require.Equal(t, "username=aladdin\npassword=open:sesame\n", stdout)
		require.Empty(t, stderr)
	})

	t.Run("NoCredentials", func(t *testing.T) {
		// Provide nothing, so that Git consults other helpers.
		exitCode, stdout, stderr := run(
			programName,
			[]string{"git", "get"},
			inputWithCapability,
			fakeGetter(t, "https://example.com/", nil, expires, nil),
		)
		require.Equal(t, 0, exitCode)
		require.Empty(t, stdout)
		require.Empty(t, stderr)
	})

	t.Run("OtherProtocol", func(t *testing.T) {
		exitCode, stdout, stderr := run(
			programName,
			[]string{"git", "get"},
			"protocol=smtp\nhost=mail.example.com\n",
			unusedGetter(t),
		)
		require.Equal(t, 0, exitCode)
		require.Empty(t, stdout)
		require.Empty(t, stderr)
	})

	t.Run("InvalidInput", func(t *testing.T) {
		exitCode, stdout, stderr := run(programName, []string{"git", "get"}, "protocol\n", unusedGetter(t))
		require.Equal(t, 1, exitCode)
		require.Empty(t, stdout)
		require.Equal(t, "bonanza_credential_helper: invalid credential line \"protocol\"\n", stderr)
	})

	t.Run("OtherHeaders", func(t *testing.T) {
		// Git can only be given an Authorization header.
		exitCode, stdout, stderr := run(
			programName,
			[]string{"git", "get"},
			inputWithCapability,
			fakeGetter(t, "https://example.com/", http.Header{"X-Token": []string{"a"}}, time.Time{}, nil),
		)
		require.Equal(t, 1, exitCode)
		require.Empty(t, stdout)
		require.Contains(t, stderr, "more than a single Authorization header")
	})

	t.Run("Newline", func(t *testing.T) {
		// Values containing newlines can't be provided to
		// Git, and would allow other attributes to be
		// injected.
		exitCode, stdout, stderr := run(
			programName,
			[]string{"git", "get"},
			inputWithCapability,
			// "aladdin:open\nquit=true"
			fakeGetter(t, "https://example.com/", http.Header{"Authorization": []string{"Basic YWxhZGRpbjpvcGVuCnF1aXQ9dHJ1ZQ=="}}, time.Time{}, nil),
		)
		require.Equal(t, 1, exitCode)
		require.Empty(t, stdout)
		require.Contains(t, stderr, "cannot be provided to Git")
	})

	t.Run("RefusedHost", func(t *testing.T) {
		exitCode, stdout, stderr := run(
			programName,
			[]string{"git", "get"},
			"protocol=https\nhost=example.org\n",
			fakeGetter(t, "https://example.org/", nil, time.Time{}, errRefusedHost),
		)
		require.Equal(t, 1, exitCode)
		require.Empty(t, stdout)
		require.Equal(t, "bonanza_credential_helper: failed to obtain credentials for \"https://example.org/\": Command is not permitted to obtain credentials for host \"example.org\"\n", stderr)
	})

	t.Run("ExpiredGrant", func(t *testing.T) {
		exitCode, stdout, stderr := run(
			programName,
			[]string{"git", "get"},
			inputWithCapability,
			fakeGetter(t, "https://example.com/", nil, time.Time{}, errExpiredGrant),
		)
		require.Equal(t, 1, exitCode)
		require.Empty(t, stdout)
		require.Contains(t, stderr, "Grant is unknown or has expired")
	})

	t.Run("ServiceError", func(t *testing.T) {
		exitCode, stdout, stderr := run(
			programName,
			[]string{"git", "get"},
			inputWithCapability,
			fakeGetter(t, "https://example.com/", nil, time.Time{}, errService),
		)
		require.Equal(t, 1, exitCode)
		require.Empty(t, stdout)
		require.Contains(t, stderr, "connection refused")
	})
}

func TestDocker(t *testing.T) {
	// Docker clients run the helper of credential store "bonanza"
	// as "docker-credential-bonanza". Errors are reported on
	// stdout.
	const programName = "/some/path/docker-credential-bonanza"

	t.Run("Usage", func(t *testing.T) {
		exitCode, stdout, _ := run(programName, nil, "", unusedGetter(t))
		require.Equal(t, 1, exitCode)
		require.Equal(t, "Usage: docker-credential-bonanza <store|get|erase|list|version>\n", stdout)

		exitCode, stdout, _ = run(programName, []string{"frobnicate"}, "", unusedGetter(t))
		require.Equal(t, 1, exitCode)
		require.Equal(t, "docker-credential-bonanza: unknown action: frobnicate\n", stdout)
	})

	t.Run("StoreEraseList", func(t *testing.T) {
		exitCode, stdout, stderr := run(programName, []string{"store"}, `{"ServerURL": "https://example.com", "Username": "aladdin", "Secret": "open:sesame"}`, unusedGetter(t))
		require.Equal(t, 0, exitCode)
		require.Empty(t, stdout)
		require.Empty(t, stderr)

		exitCode, stdout, stderr = run(programName, []string{"erase"}, "https://example.com", unusedGetter(t))
		require.Equal(t, 0, exitCode)
		require.Empty(t, stdout)
		require.Empty(t, stderr)

		exitCode, stdout, stderr = run(programName, []string{"list"}, "", unusedGetter(t))
		require.Equal(t, 0, exitCode)
		require.JSONEq(t, `{}`, stdout)
		require.Empty(t, stderr)
	})

	t.Run("BasicURL", func(t *testing.T) {
		exitCode, stdout, stderr := run(
			programName,
			[]string{"get"},
			"https://index.docker.io/v1/",
			fakeGetter(t, "https://index.docker.io/v1/", basicHeaders, expires, nil),
		)
		require.Equal(t, 0, exitCode)
		require.JSONEq(t, `{"ServerURL": "https://index.docker.io/v1/", "Username": "aladdin", "Secret": "open:sesame"}`, stdout)
		require.Empty(t, stderr)
	})

	t.Run("BasicRegistryName", func(t *testing.T) {
		// Tools such as rules_oci provide the name of the
		// registry, followed by a newline.
		exitCode, stdout, stderr := run(
			programName,
			[]string{"get"},
			"localhost:5000\n",
			fakeGetter(t, "https://localhost:5000", basicHeaders, expires, nil),
		)
		require.Equal(t, 0, exitCode)
		require.JSONEq(t, `{"ServerURL": "localhost:5000", "Username": "aladdin", "Secret": "open:sesame"}`, stdout)
		require.Empty(t, stderr)
	})

	t.Run("Bearer", func(t *testing.T) {
		exitCode, stdout, stderr := run(
			programName,
			[]string{"get"},
			"ghcr.io",
			fakeGetter(t, "https://ghcr.io", bearerHeaders, expires, nil),
		)
		require.Equal(t, 1, exitCode)
		require.Equal(t, "the credentials for \"https://ghcr.io\" use the \"Bearer\" authentication scheme, while Docker credential helpers can only provide \"Basic\" credentials\n", stdout)
		require.Empty(t, stderr)
	})

	t.Run("NoServerURL", func(t *testing.T) {
		exitCode, stdout, _ := run(programName, []string{"get"}, "\n", unusedGetter(t))
		require.Equal(t, 1, exitCode)
		require.Equal(t, "no credentials server URL\n", stdout)
	})

	t.Run("NoCredentials", func(t *testing.T) {
		// This exact message lets clients continue without
		// credentials.
		exitCode, stdout, stderr := run(
			programName,
			[]string{"get"},
			"ghcr.io",
			fakeGetter(t, "https://ghcr.io", nil, expires, nil),
		)
		require.Equal(t, 1, exitCode)
		require.Equal(t, "credentials not found in native keychain\n", stdout)
		require.Empty(t, stderr)
	})

	t.Run("RefusedHost", func(t *testing.T) {
		// Docker clients request credentials for all
		// registries, so refused hosts are reported as having
		// no credentials. The reason is written to stderr.
		exitCode, stdout, stderr := run(
			programName,
			[]string{"get"},
			"example.org",
			fakeGetter(t, "https://example.org", nil, time.Time{}, errRefusedHost),
		)
		require.Equal(t, 1, exitCode)
		require.Equal(t, "credentials not found in native keychain\n", stdout)
		require.Equal(t, "docker-credential-bonanza: failed to obtain credentials for \"https://example.org\": Command is not permitted to obtain credentials for host \"example.org\"\n", stderr)
	})

	t.Run("ExpiredGrant", func(t *testing.T) {
		exitCode, stdout, _ := run(
			programName,
			[]string{"get"},
			"example.com",
			fakeGetter(t, "https://example.com", nil, time.Time{}, errExpiredGrant),
		)
		require.Equal(t, 1, exitCode)
		require.Equal(t, "failed to obtain credentials for \"https://example.com\": Failed to obtain credentials for host \"example.com\" from the credential service: Grant is unknown or has expired\n", stdout)
	})

	t.Run("ServiceError", func(t *testing.T) {
		exitCode, stdout, _ := run(
			programName,
			[]string{"get"},
			"example.com",
			fakeGetter(t, "https://example.com", nil, time.Time{}, errService),
		)
		require.Equal(t, 1, exitCode)
		require.Contains(t, stdout, "connection refused")
	})
}
