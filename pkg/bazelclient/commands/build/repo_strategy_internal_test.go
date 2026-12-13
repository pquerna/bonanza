package build

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetRepoStrategy(t *testing.T) {
	repoPlatforms := []repoPlatform{{name: "default"}, {name: "linux"}, {name: "macos"}}

	t.Run("NoFlags", func(t *testing.T) {
		// Everything is evaluated on the default repo platform.
		strategy, err := getRepoStrategy(nil, repoPlatforms)
		require.NoError(t, err)
		require.Equal(t, repoStrategy{defaultRepoPlatformName: "default"}, strategy)
	})

	t.Run("Default", func(t *testing.T) {
		// Values without a rule set the default. Like Bazel,
		// values starting with "=" don't have a rule either.
		for _, flags := range [][]string{
			{"none"},
			{"macos", "none"},
			{"=none"},
		} {
			strategy, err := getRepoStrategy(flags, repoPlatforms)
			require.NoError(t, err)
			require.Equal(t, repoStrategy{defaultRepoPlatformName: "none"}, strategy)
		}
	})

	t.Run("Rules", func(t *testing.T) {
		// Entries are sorted by rule, and identifiers are
		// normalized, so that they match the ones used by the
		// build.
		strategy, err := getRepoStrategy([]string{
			"none",
			"http_archive=none",
			"git_repository=linux",
			"@@rules_foo+//pkg:pkg%git_repository=macos",
			"@@rules_foo+//pkg:defs.bzl%_impl=default",
		}, repoPlatforms)
		require.NoError(t, err)
		require.Equal(t, repoStrategy{
			defaultRepoPlatformName: "none",
			entries: []repoStrategyEntry{
				{rule: "@@rules_foo+//pkg%git_repository", repoPlatformName: "macos"},
				{rule: "@@rules_foo+//pkg:defs.bzl%_impl", repoPlatformName: "default"},
				{rule: "git_repository", repoPlatformName: "linux"},
				{rule: "http_archive", repoPlatformName: "none"},
			},
		}, strategy)
	})

	t.Run("LastWins", func(t *testing.T) {
		// Like Bazel's --strategy, the last value that is
		// provided for a rule wins. Entries for names and for
		// identifiers are independent.
		strategy, err := getRepoStrategy([]string{
			"git_repository=linux",
			"http_archive=linux",
			"@@rules_foo+//pkg:pkg%git_repository=linux",
			"git_repository=none",
			"@@rules_foo+//pkg%git_repository=macos",
			"git_repository=macos",
		}, repoPlatforms)
		require.NoError(t, err)
		require.Equal(t, repoStrategy{
			defaultRepoPlatformName: "default",
			entries: []repoStrategyEntry{
				{rule: "@@rules_foo+//pkg%git_repository", repoPlatformName: "macos"},
				{rule: "git_repository", repoPlatformName: "macos"},
				{rule: "http_archive", repoPlatformName: "linux"},
			},
		}, strategy)
	})

	t.Run("UnknownRepoPlatform", func(t *testing.T) {
		// Like Bazel, which rejects unknown strategies.
		_, err := getRepoStrategy([]string{"git_repository=freebsd"}, repoPlatforms)
		require.EqualError(t, err, "--repo_strategy=git_repository=freebsd: \"freebsd\" is not a repo platform, valid values are: default, linux, macos, none")

		_, err = getRepoStrategy([]string{"freebsd"}, repoPlatforms)
		require.EqualError(t, err, "--repo_strategy=freebsd: \"freebsd\" is not a repo platform, valid values are: default, linux, macos, none")

		// Like Bazel, values are split at the first "=".
		_, err = getRepoStrategy([]string{"git_repository=linux=macos"}, repoPlatforms)
		require.EqualError(t, err, "--repo_strategy=git_repository=linux=macos: \"linux=macos\" is not a repo platform, valid values are: default, linux, macos, none")

		// Unlike Bazel, a single repo platform is provided.
		_, err = getRepoStrategy([]string{"git_repository=linux,macos"}, repoPlatforms)
		require.EqualError(t, err, "--repo_strategy=git_repository=linux,macos: \"linux,macos\" is not a repo platform, valid values are: default, linux, macos, none")
	})

	t.Run("InvalidRule", func(t *testing.T) {
		for _, rule := range []string{
			"git-repository",
			"//tools/build_defs/repo:git.bzl%git_repository",
			"@bazel_tools//tools/build_defs/repo:git.bzl%git_repository",
			"@@bazel_tools+//tools/build_defs/repo:git.bzl",
		} {
			_, err := getRepoStrategy([]string{rule + "=linux"}, repoPlatforms)
			require.ErrorContains(t, err, "is neither the name nor the canonical Starlark identifier of a module extension or repository rule", rule)
		}
	})
}
