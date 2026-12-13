package analysis

import (
	"testing"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/stretchr/testify/require"
)

func TestGetRelativeSymlinkTarget(t *testing.T) {
	// Targets of symbolic links captured from the repo platform,
	// where resolution starts in the directory containing the
	// symbolic link.
	for _, testCase := range []struct {
		dPath     string
		target    string
		newTarget string
	}{
		// Relative targets that don't escape the root directory
		// should be preserved, albeit normalized.
		{".", "foo", "foo"},
		{"a", "../foo", "../foo"},
		{"a/b/c", "../../bin/foo", "../../bin/foo"},
		{"a", "./b//c/", "b/c/"},

		// ".." components following other components should
		// be preserved, as the preceding components may be
		// symbolic links.
		{"a", "b/../../c", "b/../../c"},

		// Absolute targets should be made relative to the root
		// directory.
		{".", "/etc/alternatives/java", "etc/alternatives/java"},
		{"a/b/c", "/etc/alternatives/java", "../../../etc/alternatives/java"},
		{".", "/", "."},
		{"a/b", "/", "../.."},
		{"etc/foo", "/etc/x", "../x"},

		// Trailing slashes should be preserved.
		{"a/b", "/etc/foo/", "../../etc/foo/"},

		// As "/.." resolves to "/", leading ".." components
		// escaping the root directory should be dropped.
		{"a", "../../foo", "../foo"},
		{".", "../..", "."},
		{"a/b", "/../foo", "../../foo"},

		// Symbolic links contained in Debian's OpenJDK
		// packages. Relative targets ascending above the
		// captured directory should be preserved, as the
		// captured directory is placed at the same location
		// within copied_from_repo_platform.
		{"usr/lib/jvm/java-21-openjdk-amd64", "../../../share/doc/openjdk-21-jre-headless", "../../../share/doc/openjdk-21-jre-headless"},
		{"usr/lib/jvm/java-21-openjdk-amd64/lib", "../../openjdk-21/src.zip", "../../openjdk-21/src.zip"},
		{"usr/lib/jvm/java-21-openjdk-amd64/lib", "../../../x86_64-linux-gnu/jni/libatk-wrapper.so", "../../../x86_64-linux-gnu/jni/libatk-wrapper.so"},
		{"usr/lib/jvm/java-21-openjdk-amd64/lib", "/etc/java-21-openjdk/security", "../../../../../etc/java-21-openjdk/security"},
	} {
		dPath, err := parseForwardPath(testCase.dPath, path.NewRelativeScopeWalker)
		require.NoError(t, err, testCase)
		newTarget, err := getRelativeSymlinkTarget(dPath, path.UNIXFormat.NewParser(testCase.target), dPath)
		require.NoError(t, err, testCase)
		require.Equal(t, testCase.newTarget, newTarget.GetUNIXString(), testCase)
	}

	// Symbolic links pointing to the repo platform, where
	// resolution starts in copied_from_repo_platform.
	for _, testCase := range []struct {
		repoPlatformName string
		symlinkDirectory string
		target           string
		newTarget        string
	}{
		{"default", ".", "/usr/lib/libfoo.so", "external/copied_from_repo_platform/usr/lib/libfoo.so"},
		{"default", "external/myrepo+/lib", "/usr/lib/libfoo.so", "../../copied_from_repo_platform/usr/lib/libfoo.so"},
		{"default", "external/myrepo+/lib", "/usr/lib/../bin/java", "../../copied_from_repo_platform/usr/lib/../bin/java"},
		{"default", "external/myrepo+/lib", "/etc/foo/", "../../copied_from_repo_platform/etc/foo/"},
		// Files of other repo platforms are placed in a
		// directory of their own.
		{"macos", "external/myrepo+/lib", "/usr/lib/libfoo.dylib", "../../copied_from_repo_platform.macos/usr/lib/libfoo.dylib"},
	} {
		symlinkDirectory, err := parseForwardPath(testCase.symlinkDirectory, path.NewRelativeScopeWalker)
		require.NoError(t, err, testCase)
		newTarget, err := getRelativeSymlinkTarget(
			getCopiedFromRepoPlatformDirectoryPath(testCase.repoPlatformName),
			path.NewForceRelativeParser(path.UNIXFormat.NewParser(testCase.target)),
			symlinkDirectory,
		)
		require.NoError(t, err, testCase)
		require.Equal(t, testCase.newTarget, newTarget.GetUNIXString(), testCase)
	}
}
