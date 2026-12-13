package analysis

import (
	"slices"
	"testing"

	model_core "bonanza.build/pkg/model/core"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/stretchr/testify/require"
)

func TestGetRepoPlatformSourceTreeKeyPath(t *testing.T) {
	for _, testCase := range []struct {
		repoPlatformName string
		hostPath         string
		expected         string
	}{
		{"default", "/usr/lib", "copied_from_repo_platform/usr/lib"},
		{"default", "/usr/lib/../bin/java", "copied_from_repo_platform/usr/lib/../bin/java"},
		// Trailing slashes are not part of the key.
		{"default", "/etc/foo/", "copied_from_repo_platform/etc/foo"},
		// Paths on other repo platforms are placed in a fictive
		// repo of their own.
		{"macos", "/usr/lib", "copied_from_repo_platform.macos/usr/lib"},
	} {
		b, scopeWalker := path.EmptyBuilder.Join(path.VoidScopeWalker)
		require.NoError(t, path.Resolve(path.UNIXFormat.NewParser(testCase.hostPath), scopeWalker))
		keyPath, err := getRepoPlatformSourceTreeKeyPath(testCase.repoPlatformName, b)
		require.NoError(t, err, testCase)
		require.Equal(t, testCase.expected, keyPath, testCase)
	}
}

func TestGetRepoPlatformNameFromCopiedFromRepoPlatformName(t *testing.T) {
	for repoName, expected := range map[string]string{
		"copied_from_repo_platform":           "default",
		"copied_from_repo_platform.macos":     "macos",
		"copied_from_repo_platform.linux-arm": "linux-arm",
	} {
		repoPlatformName, ok := getRepoPlatformNameFromCopiedFromRepoPlatformName(repoName)
		require.True(t, ok, repoName)
		require.Equal(t, expected, repoPlatformName, repoName)
		require.Equal(t, repoName, getCopiedFromRepoPlatformComponent(repoPlatformName).String())
	}

	for _, repoName := range []string{
		// Actual repos.
		"rules_go+",
		"copied_from_repo_platform+",
		"copied_from_repo_platform_macos",
		// The default repo platform has only one spelling.
		"copied_from_repo_platform.default",
	} {
		_, ok := getRepoPlatformNameFromCopiedFromRepoPlatformName(repoName)
		require.False(t, ok, repoName)
	}
}

func TestGetRepoPlatformAbsolutePath(t *testing.T) {
	for _, testCase := range []struct {
		hostPath path.Parser
		expected string
	}{
		{path.ForwardPath{}, "/"},
		{path.NewForwardPath(path.MustNewComponent("a"), path.MustNewComponent("b")), "/a/b"},
		{path.UNIXFormat.NewParser("usr/lib/../bin/java"), "/usr/lib/../bin/java"},
	} {
		absolutePath, err := getRepoPlatformAbsolutePath(testCase.hostPath)
		require.NoError(t, err)
		require.Equal(t, testCase.expected, absolutePath)
	}
}

func TestFindUncapturedRepoPlatformSymlinks(t *testing.T) {
	// Layout of Debian's OpenJDK package. Symbolic links whose
	// targets ascend above the captured directory, or are
	// absolute, need to be captured separately. This includes
	// symbolic links that are dangling on the host.
	lib := &testChangeTrackingDirectory{}
	lib.setSymlinkSimple(newTestComponent("src.zip"), path.UNIXFormat.NewParser("../../openjdk-21/src.zip"))
	lib.setSymlinkSimple(newTestComponent("libatk-wrapper.so"), path.UNIXFormat.NewParser("../../../x86_64-linux-gnu/jni/libatk-wrapper.so"))
	lib.setSymlinkSimple(newTestComponent("security"), path.UNIXFormat.NewParser("/etc/java-21-openjdk/security"))
	lib.setSymlinkSimple(newTestComponent("release"), path.UNIXFormat.NewParser("../release"))
	jdk := &testChangeTrackingDirectory{}
	jdk.setSymlinkSimple(newTestComponent("docs"), path.UNIXFormat.NewParser("../../../share/doc/openjdk-21-jre-headless"))
	jdk.setSymlinkSimple(newTestComponent("release"), path.UNIXFormat.NewParser("RELEASE"))
	jdk.setFileSimple(newTestComponent("RELEASE"), newTestFile(t, "JAVA_VERSION=21", false))
	jdk.setDirectorySimple(newTestComponent("lib"), lib)

	jdkPath, err := parseForwardPath("usr/lib/jvm/java-21-openjdk-amd64", path.NewRelativeScopeWalker)
	require.NoError(t, err)
	var uncapturedSymlinkPaths []string
	require.NoError(t, findUncapturedRepoPlatformSymlinks(
		jdk,
		&changeTrackingDirectoryLoadOptions[model_core.CreatedObjectTree]{context: t.Context()},
		jdkPath,
		0,
		&uncapturedSymlinkPaths,
	))
	slices.Sort(uncapturedSymlinkPaths)
	require.Equal(t, []string{
		"/usr/lib/jvm/java-21-openjdk-amd64/docs",
		"/usr/lib/jvm/java-21-openjdk-amd64/lib/libatk-wrapper.so",
		"/usr/lib/jvm/java-21-openjdk-amd64/lib/security",
		"/usr/lib/jvm/java-21-openjdk-amd64/lib/src.zip",
	}, uncapturedSymlinkPaths)
}
