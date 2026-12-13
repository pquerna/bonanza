package build

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetRepoPlatforms(t *testing.T) {
	lookupEnv := func(name string) (string, bool) {
		if name == "CLIENT" {
			return "from client", true
		}
		return "", false
	}
	key := func(s string) string {
		return base64.StdEncoding.EncodeToString([]byte(s))
	}

	t.Run("NoFlags", func(t *testing.T) {
		// The default repo platform always exists, even if it
		// has no workers or properties.
		platforms, err := getRepoPlatforms(repoPlatformFlags{}, lookupEnv)
		require.NoError(t, err)
		require.Equal(t, []repoPlatform{{name: "default"}}, platforms)
	})

	t.Run("Default", func(t *testing.T) {
		// Flags that don't name a repo platform apply to the
		// default one.
		platforms, err := getRepoPlatforms(repoPlatformFlags{
			defaultExecPKIXPublicKey: key("default key"),
			osArch:                   []string{"amd64"},
			osName:                   []string{"linux"},
		}, lookupEnv)
		require.NoError(t, err)
		require.Equal(t, []repoPlatform{
			{name: "default", execPKIXPublicKey: []byte("default key"), osArch: "amd64", osName: "linux"},
		}, platforms)
	})

	t.Run("Named", func(t *testing.T) {
		// Repo platforms exist if any flag names them, and are
		// returned sorted by name. Keys may contain "=", as
		// names can't.
		platforms, err := getRepoPlatforms(repoPlatformFlags{
			defaultExecPKIXPublicKey: key("default key"),
			execPKIXPublicKeys:       []string{"macos=" + key("macos key!")},
			osArch:                   []string{"amd64", "macos=aarch64", "empty-host=riscv64"},
			osName:                   []string{"linux", "macos=mac os x"},
			environment: []string{
				"macos=PATH=/opt/homebrew/bin:/usr/bin",
				"macos=CLIENT",
				"macos=UNSET",
				"windows=PATH=C:\\Windows",
			},
		}, lookupEnv)
		require.NoError(t, err)
		require.Equal(t, []repoPlatform{
			{name: "default", execPKIXPublicKey: []byte("default key"), osArch: "amd64", osName: "linux"},
			{name: "empty-host", osArch: "riscv64"},
			{
				name:              "macos",
				execPKIXPublicKey: []byte("macos key!"),
				osArch:            "aarch64",
				osName:            "mac os x",
				environment: map[string]string{
					"PATH":   "/opt/homebrew/bin:/usr/bin",
					"CLIENT": "from client",
				},
			},
			{name: "windows", environment: map[string]string{"PATH": "C:\\Windows"}},
		}, platforms)
	})

	t.Run("LastWins", func(t *testing.T) {
		platforms, err := getRepoPlatforms(repoPlatformFlags{
			execPKIXPublicKeys: []string{"macos=" + key("old"), "macos=" + key("new")},
			osArch:             []string{"x86", "amd64", "macos=amd64", "macos=aarch64"},
			osName:             []string{"default=freebsd", "linux"},
			environment:        []string{"macos=A=1", "default=A=2", "macos=A=3"},
		}, lookupEnv)
		require.NoError(t, err)
		require.Equal(t, []repoPlatform{
			{name: "default", osArch: "amd64", osName: "linux", environment: map[string]string{"A": "2"}},
			{name: "macos", execPKIXPublicKey: []byte("new"), osArch: "aarch64", environment: map[string]string{"A": "3"}},
		}, platforms)
	})

	t.Run("DefaultByName", func(t *testing.T) {
		platforms, err := getRepoPlatforms(repoPlatformFlags{
			execPKIXPublicKeys: []string{"default=" + key("default key")},
		}, lookupEnv)
		require.NoError(t, err)
		require.Equal(t, []repoPlatform{{name: "default", execPKIXPublicKey: []byte("default key")}}, platforms)

		_, err = getRepoPlatforms(repoPlatformFlags{
			defaultExecPKIXPublicKey: key("default key"),
			execPKIXPublicKeys:       []string{"default=" + key("default key")},
		}, lookupEnv)
		require.EqualError(t, err, "--repo_platform_exec_pkix_public_key and --repo_platform=default=... cannot both be provided")
	})

	t.Run("Invalid", func(t *testing.T) {
		for _, testCase := range []struct {
			flags repoPlatformFlags
			err   string
		}{
			{repoPlatformFlags{execPKIXPublicKeys: []string{"macos"}}, "--repo_platform=macos is not of shape <name>=<PKIX public key>"},
			{repoPlatformFlags{execPKIXPublicKeys: []string{"macos="}}, "--repo_platform=macos=: PKIX public key is empty"},
			{repoPlatformFlags{execPKIXPublicKeys: []string{"macos=???"}}, "--repo_platform=macos=???: failed to base64 decode PKIX public key: illegal base64 data at input byte 0"},
			{repoPlatformFlags{execPKIXPublicKeys: []string{"mac os=" + key("k")}}, "--repo_platform=mac os=aw==: repo platform name \"mac os\" does not match ^[A-Za-z0-9_-]+$"},
			{repoPlatformFlags{defaultExecPKIXPublicKey: "???"}, "failed to base64 decode --repo_platform_exec_pkix_public_key: illegal base64 data at input byte 0"},
			{repoPlatformFlags{osName: []string{"=linux"}}, "--repo_platform_os_name==linux: repo platform name \"\" does not match ^[A-Za-z0-9_-]+$"},
			{repoPlatformFlags{osArch: []string{"a+b=amd64"}}, "--repo_platform_os_arch=a+b=amd64: repo platform name \"a+b\" does not match ^[A-Za-z0-9_-]+$"},
			{repoPlatformFlags{osName: []string{"none=linux"}}, "--repo_platform_os_name=none=linux: repo platform \"none\" is built in, and cannot be given properties"},
			{repoPlatformFlags{environment: []string{"PATH"}}, "--repo_platform_env=PATH is not of shape <name>=<variable>[=<value>]"},
			{repoPlatformFlags{environment: []string{"macos==1"}}, "--repo_platform_env of repo platform \"macos\": environment variable name of \"=1\" is empty"},
		} {
			_, err := getRepoPlatforms(testCase.flags, lookupEnv)
			require.EqualError(t, err, testCase.err)
		}
	})
}
