package build

import (
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// defaultRepoPlatformName is the name of the repo platform that the
// flags that don't name a repo platform apply to.
const defaultRepoPlatformName = "default"

var validRepoPlatformNameRegexp = regexp.MustCompile("^[A-Za-z0-9_-]+$")

// repoPlatform holds the properties of a repo platform, as provided
// through the --repo_platform* flags.
type repoPlatform struct {
	name              string
	execPKIXPublicKey []byte
	osArch            string
	osName            string
	// Environment variables that take precedence over the ones
	// provided through --repo_env.
	environment map[string]string
}

// repoPlatformFlags holds the values of all flags that declare repo
// platforms or set their properties.
type repoPlatformFlags struct {
	// --repo_platform_exec_pkix_public_key.
	defaultExecPKIXPublicKey string
	// --repo_platform, of shape <name>=<key>.
	execPKIXPublicKeys []string
	// --repo_platform_os_arch and --repo_platform_os_name, of shape
	// [<name>=]<value>.
	osArch []string
	osName []string
	// --repo_platform_env, of shape <name>=<variable>[=<value>].
	environment []string
}

// getRepoPlatforms converts the values of the --repo_platform* flags
// to a list of repo platforms that is sorted by name. A repo platform
// exists if any flag names it. The default repo platform always
// exists.
//
// If a property of a repo platform is provided multiple times, the
// last value wins.
func getRepoPlatforms(flags repoPlatformFlags, lookupEnv func(string) (string, bool)) ([]repoPlatform, error) {
	platforms := map[string]*repoPlatform{}
	getPlatform := func(name string) (*repoPlatform, error) {
		if !validRepoPlatformNameRegexp.MatchString(name) {
			return nil, fmt.Errorf("repo platform name %#v does not match %s", name, validRepoPlatformNameRegexp.String())
		}
		if name == noneRepoPlatformName {
			return nil, fmt.Errorf("repo platform %#v is built in, and cannot be given properties", name)
		}
		platform, ok := platforms[name]
		if !ok {
			platform = &repoPlatform{name: name}
			platforms[name] = platform
		}
		return platform, nil
	}
	defaultPlatform, _ := getPlatform(defaultRepoPlatformName)

	for _, flag := range flags.execPKIXPublicKeys {
		name, key, ok := strings.Cut(flag, "=")
		if !ok {
			return nil, fmt.Errorf("--repo_platform=%s is not of shape <name>=<PKIX public key>", flag)
		}
		platform, err := getPlatform(name)
		if err != nil {
			return nil, fmt.Errorf("--repo_platform=%s: %w", flag, err)
		}
		if platform.execPKIXPublicKey, err = base64.StdEncoding.DecodeString(key); err != nil {
			return nil, fmt.Errorf("--repo_platform=%s: failed to base64 decode PKIX public key: %w", flag, err)
		}
		if len(platform.execPKIXPublicKey) == 0 {
			return nil, fmt.Errorf("--repo_platform=%s: PKIX public key is empty", flag)
		}
	}
	if flags.defaultExecPKIXPublicKey != "" {
		if defaultPlatform.execPKIXPublicKey != nil {
			return nil, errors.New("--repo_platform_exec_pkix_public_key and --repo_platform=" + defaultRepoPlatformName + "=... cannot both be provided")
		}
		var err error
		if defaultPlatform.execPKIXPublicKey, err = base64.StdEncoding.DecodeString(flags.defaultExecPKIXPublicKey); err != nil {
			return nil, fmt.Errorf("failed to base64 decode --repo_platform_exec_pkix_public_key: %w", err)
		}
	}

	for _, property := range []struct {
		flagName string
		flags    []string
		field    func(*repoPlatform) *string
	}{
		{"repo_platform_os_arch", flags.osArch, func(p *repoPlatform) *string { return &p.osArch }},
		{"repo_platform_os_name", flags.osName, func(p *repoPlatform) *string { return &p.osName }},
	} {
		for _, flag := range property.flags {
			name, value, ok := strings.Cut(flag, "=")
			if !ok {
				name, value = defaultRepoPlatformName, flag
			}
			platform, err := getPlatform(name)
			if err != nil {
				return nil, fmt.Errorf("--%s=%s: %w", property.flagName, flag, err)
			}
			*property.field(platform) = value
		}
	}

	environmentFlags := map[*repoPlatform][]string{}
	for _, flag := range flags.environment {
		name, variable, ok := strings.Cut(flag, "=")
		if !ok {
			return nil, fmt.Errorf("--repo_platform_env=%s is not of shape <name>=<variable>[=<value>]", flag)
		}
		platform, err := getPlatform(name)
		if err != nil {
			return nil, fmt.Errorf("--repo_platform_env=%s: %w", flag, err)
		}
		environmentFlags[platform] = append(environmentFlags[platform], variable)
	}
	for platform, variables := range environmentFlags {
		var err error
		if platform.environment, err = getRepoEnvironment(variables, lookupEnv); err != nil {
			return nil, fmt.Errorf("--repo_platform_env of repo platform %#v: %w", platform.name, err)
		}
	}

	sortedPlatforms := make([]repoPlatform, 0, len(platforms))
	for _, name := range slices.Sorted(maps.Keys(platforms)) {
		sortedPlatforms = append(sortedPlatforms, *platforms[name])
	}
	return sortedPlatforms, nil
}
