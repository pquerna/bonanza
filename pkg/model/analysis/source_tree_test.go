package analysis_test

import (
	"context"
	"testing"

	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestSourceTree(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	file := func(name string) *testFileNode {
		return &testFileNode{Name: name, Properties: &model_filesystem_pb.FilePropertiesBuilder{}}
	}

	// Source tree of repo "myrepo+", which also contains the parts
	// of "otherrepo+" that its symbolic links can reach. It is
	// returned as the value of the parent of any path that is
	// requested. As it is a closed superset of the actual value of
	// the parent, narrowing it yields the same results.
	parentRootDirectory := func() []*model_filesystem_pb.DirectoryEntryBuilder {
		return withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(&testLeaves{
					Files: []*testFileNode{file("file1"), file("file2"), file("file3")},
					Symlinks: []*testSymlinkNode{
						{Name: "dangling", Target: "dir1/nested/missing"},
						{Name: "loop", Target: "loop"},
					},
				}),
				directoryNode("dir1", withDirectories(
					newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{
							{Name: "dir2", Target: "../dir2"},
							{Name: "file1", Target: "../file1"},
							{Name: "file5", Target: "../../otherrepo+/file5"},
							{Name: "missing", Target: "../../otherrepo+/missing"},
						},
					}),
					directoryNode("nested", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{
							{Name: "file3", Target: "../../file3"},
						},
					})),
				)),
				directoryNode("dir2", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "file2", Target: "../file2"},
						{Name: "self", Target: "."},
					},
				})),
			)),
			directoryNode("otherrepo+", newTestDirectory(&testLeaves{
				Files: []*testFileNode{file("file5")},
			})),
		)
	}

	compute := func(t *testing.T, keyPath, parentPath string) (model_analysis.PatchedSourceTreeValue[model_core.CreatedObjectTree], error) {
		e := NewMockSourceTreeEnvironmentForTesting(ctrl)
		if parentPath != "" {
			e.EXPECT().GetDirectoryCreationParametersObject(
				eqKey(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{}),
			).Return(bct.newDirectoryCreationParameters(), true)
			e.EXPECT().GetDirectoryAccessParametersObject(
				eqKey(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{}),
			).Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
				DirectoryEntries: model_parser.LookupParsedObjectReader(
					bct.parsedObjectPoolIngester,
					model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](),
				),
			}, true)
			e.EXPECT().GetSourceTreeValue(
				eqKey((&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(parentPath)),
			).Return(newBuilderView[model_analysis_pb.SourceTree_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.SourceTree_ValueBuilder {
				return setTestMessages(&model_analysis_pb.SourceTree_ValueBuilder{}, parentRootDirectory(), (*model_analysis_pb.SourceTree_ValueBuilder).SetRootDirectory)
			}))
			e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).
				DoAndReturn(func(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
					return model_core.CreatedObjectTree(createdObject), nil
				}).AnyTimes()
		}
		return bct.computer.ComputeSourceTreeValue(
			ctx,
			testBuilderView[model_analysis_pb.SourceTree_KeyView]((&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(keyPath)),
			e,
		)
	}

	requireValue := func(t *testing.T, keyPath, parentPath string, want []*model_filesystem_pb.DirectoryEntryBuilder) {
		t.Helper()
		value, err := compute(t, keyPath, parentPath)
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.SourceTree_ValueBuilder {
			return setTestMessages(&model_analysis_pb.SourceTree_ValueBuilder{}, want, (*model_analysis_pb.SourceTree_ValueBuilder).SetRootDirectory)
		}, value)
		value.Discard()
	}

	t.Run("InvalidPath", func(t *testing.T) {
		// Keys must be in canonical form. In particular, they
		// may not have a trailing slash, as that would cause
		// the same path to be captured under multiple keys.
		for _, keyPath := range []string{"myrepo+/", "myrepo+//file1", "myrepo+/./file1", "myrepo+/dir1/..", "myrepo+/dir1/", "myrepo+/dir1/nested/"} {
			_, err := compute(t, keyPath, "")
			require.ErrorContains(t, err, "invalid path component", keyPath)
		}
	})

	t.Run("File", func(t *testing.T) {
		requireValue(t, "myrepo+/file1", "myrepo+", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", newTestDirectory(&testLeaves{
				Files: []*testFileNode{file("file1")},
			})),
		))
	})

	t.Run("Directory", func(t *testing.T) {
		// Directories are copied in full, together with
		// anything that symbolic links contained in them can
		// reach, including files in other repos. Dangling
		// symbolic links are copied as is.
		requireValue(t, "myrepo+/dir1", "myrepo+", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(&testLeaves{
					Files: []*testFileNode{file("file1"), file("file2"), file("file3")},
				}),
				directoryNode("dir1", withDirectories(
					newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{
							{Name: "dir2", Target: "../dir2"},
							{Name: "file1", Target: "../file1"},
							{Name: "file5", Target: "../../otherrepo+/file5"},
							{Name: "missing", Target: "../../otherrepo+/missing"},
						},
					}),
					directoryNode("nested", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{
							{Name: "file3", Target: "../../file3"},
						},
					})),
				)),
				directoryNode("dir2", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "file2", Target: "../file2"},
						{Name: "self", Target: "."},
					},
				})),
			)),
			directoryNode("otherrepo+", newTestDirectory(&testLeaves{
				Files: []*testFileNode{file("file5")},
			})),
		))
	})

	t.Run("SymlinkToOtherRepo", func(t *testing.T) {
		requireValue(t, "myrepo+/dir1/file5", "myrepo+/dir1", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("dir1", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "file5", Target: "../../otherrepo+/file5"},
					},
				})),
			)),
			directoryNode("otherrepo+", newTestDirectory(&testLeaves{
				Files: []*testFileNode{file("file5")},
			})),
		))
	})

	t.Run("SymlinksInPath", func(t *testing.T) {
		// Symbolic links that need to be followed to reach the
		// requested path should be copied as well.
		requireValue(t, "myrepo+/dir1/dir2/file2", "myrepo+/dir1/dir2", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(&testLeaves{
					Files: []*testFileNode{file("file2")},
				}),
				directoryNode("dir1", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "dir2", Target: "../dir2"},
					},
				})),
				directoryNode("dir2", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "file2", Target: "../file2"},
					},
				})),
			)),
		))
	})

	t.Run("NonExistent", func(t *testing.T) {
		requireValue(t, "myrepo+/dir1/nonexistent", "myrepo+/dir1", newTestDirectory(emptyLeaves))
	})

	t.Run("ParentIsFile", func(t *testing.T) {
		requireValue(t, "myrepo+/file1/child", "myrepo+/file1", newTestDirectory(emptyLeaves))
	})

	t.Run("ParentIsDanglingSymlink", func(t *testing.T) {
		requireValue(t, "myrepo+/dangling/child", "myrepo+/dangling", newTestDirectory(emptyLeaves))
	})

	t.Run("DanglingSymlink", func(t *testing.T) {
		// If the path is a symbolic link whose target does not
		// exist, everything up to the point where resolution
		// fails should be retained, so that resolving the path
		// within the value fails in the same way.
		requireValue(t, "myrepo+/dangling", "myrepo+", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "dangling", Target: "dir1/nested/missing"},
					},
				}),
				directoryNode("dir1", withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("nested", newTestDirectory(emptyLeaves)),
				)),
			)),
		))
	})

	t.Run("SymlinkLoop", func(t *testing.T) {
		requireValue(t, "myrepo+/loop", "myrepo+", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", newTestDirectory(&testLeaves{
				Symlinks: []*testSymlinkNode{
					{Name: "loop", Target: "loop"},
				},
			})),
		))
	})
}

func TestSourceTreeRepoPlatform(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	file := func(name string) *testFileNode {
		return &testFileNode{Name: name, Properties: &model_filesystem_pb.FilePropertiesBuilder{}}
	}

	// hostPathValue describes the value of RepoPlatformHostPath for
	// a given path.
	type hostPathValue struct {
		rootDirectory []*model_filesystem_pb.DirectoryEntryBuilder
	}

	computeOnRepoPlatform := func(t *testing.T, repoPlatformName, keyPath string, hostPaths map[string]hostPathValue) (model_analysis.PatchedSourceTreeValue[model_core.CreatedObjectTree], error) {
		e := NewMockSourceTreeEnvironmentForTesting(ctrl)
		e.EXPECT().GetDirectoryCreationParametersObject(
			eqKey(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{}),
		).Return(bct.newDirectoryCreationParameters(), true).AnyTimes()
		e.EXPECT().GetDirectoryAccessParametersObject(
			eqKey(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{}),
		).Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
			DirectoryEntries: model_parser.LookupParsedObjectReader(
				bct.parsedObjectPoolIngester,
				model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](),
			),
		}, true).AnyTimes()
		for hostPath, value := range hostPaths {
			// Each path should only be requested once, even
			// if symbolic links form a cycle.
			e.EXPECT().GetRepoPlatformHostPathValue(
				eqKey((&model_analysis_pb.RepoPlatformHostPath_KeyBuilder{}).
					SetRepoPlatformName(repoPlatformName).
					SetAbsolutePath(hostPath)),
			).Return(newBuilderView[model_analysis_pb.RepoPlatformHostPath_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoPlatformHostPath_ValueBuilder {
				return setTestMessages(&model_analysis_pb.RepoPlatformHostPath_ValueBuilder{}, value.rootDirectory, (*model_analysis_pb.RepoPlatformHostPath_ValueBuilder).SetRootDirectory)
			}))
		}
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
				return model_core.CreatedObjectTree(createdObject), nil
			}).AnyTimes()
		return bct.computer.ComputeSourceTreeValue(
			ctx,
			testBuilderView[model_analysis_pb.SourceTree_KeyView]((&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(keyPath)),
			e,
		)
	}

	compute := func(t *testing.T, keyPath string, hostPaths map[string]hostPathValue) (model_analysis.PatchedSourceTreeValue[model_core.CreatedObjectTree], error) {
		return computeOnRepoPlatform(t, "default", keyPath, hostPaths)
	}

	requireValue := func(t *testing.T, value model_analysis.PatchedSourceTreeValue[model_core.CreatedObjectTree], err error, want []*model_filesystem_pb.DirectoryEntryBuilder) {
		t.Helper()
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.SourceTree_ValueBuilder {
			return setTestMessages(&model_analysis_pb.SourceTree_ValueBuilder{}, want, (*model_analysis_pb.SourceTree_ValueBuilder).SetRootDirectory)
		}, value)

		// Symbolic links contained in copied_from_repo_platform
		// should not escape it. As it is the only directory
		// contained in the root directory, its contents are
		// stored in the first entry.
		for entry := range testBuilderView[model_analysis_pb.SourceTree_ValueView](value.Message).GetRootDirectory().Values() {
			levels, err := model_filesystem.GetDirectoryMaximumSymlinkEscapementLevels(entry.GetLeaf().GetDirectoryContents().GetElements())
			require.NoError(t, err)
			require.Equal(t, uint32(0), *levels)
			break
		}
		value.Discard()
	}

	t.Run("RootDirectory", func(t *testing.T) {
		_, err := compute(t, "copied_from_repo_platform", nil)
		require.EqualError(t, err, "the root directory of the repo platform cannot be captured")
	})

	t.Run("Closure", func(t *testing.T) {
		// On a system with a merged /usr, capturing a JDK
		// through /lib yields a symbolic link for /lib. The JDK
		// contains a symbolic link pointing to /etc, which
		// needs to be captured separately. That symbolic link
		// points back into the JDK.
		value, err := compute(t, "copied_from_repo_platform/lib/jvm/java-17", map[string]hostPathValue{
			"/lib/jvm/java-17": {
				rootDirectory: withDirectories(
					newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "lib", Target: "usr/lib"}},
					}),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("lib", withDirectories(newTestDirectory(emptyLeaves),
							directoryNode("jvm", withDirectories(newTestDirectory(emptyLeaves),
								directoryNode("java-17", withDirectories(newTestDirectory(emptyLeaves),
									directoryNode("bin", newTestDirectory(&testLeaves{
										Files: []*testFileNode{file("java")},
										Symlinks: []*testSymlinkNode{
											{Name: "javac", Target: "../../../../../etc/alternatives/javac"},
										},
									})),
								)),
							)),
						)),
					)),
				),
			},
			"/usr/lib/jvm/java-17/bin/javac": {
				rootDirectory: withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("etc", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("alternatives", newTestDirectory(&testLeaves{
							Symlinks: []*testSymlinkNode{
								{Name: "javac", Target: "../../usr/lib/jvm/java-17/bin/java"},
							},
						})),
					)),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("lib", withDirectories(newTestDirectory(emptyLeaves),
							directoryNode("jvm", withDirectories(newTestDirectory(emptyLeaves),
								directoryNode("java-17", withDirectories(newTestDirectory(emptyLeaves),
									directoryNode("bin", newTestDirectory(&testLeaves{
										Files: []*testFileNode{file("java")},
										Symlinks: []*testSymlinkNode{
											{Name: "javac", Target: "../../../../../etc/alternatives/javac"},
										},
									})),
								)),
							)),
						)),
					)),
				),
			},
		})
		requireValue(t, value, err, withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("copied_from_repo_platform", withDirectories(
				newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{{Name: "lib", Target: "usr/lib"}},
				}),
				directoryNode("etc", withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("alternatives", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{
							{Name: "javac", Target: "../../usr/lib/jvm/java-17/bin/java"},
						},
					})),
				)),
				directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("lib", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("jvm", withDirectories(newTestDirectory(emptyLeaves),
							directoryNode("java-17", withDirectories(newTestDirectory(emptyLeaves),
								directoryNode("bin", newTestDirectory(&testLeaves{
									Files: []*testFileNode{file("java")},
									Symlinks: []*testSymlinkNode{
										{Name: "javac", Target: "../../../../../etc/alternatives/javac"},
									},
								})),
							)),
						)),
					)),
				)),
			)),
		))
	})

	t.Run("DebianJDK", func(t *testing.T) {
		// Debian's OpenJDK packages contain symbolic links
		// whose targets ascend above the JDK's directory, or
		// are absolute. One of them is dangling, as it points
		// into a package that is not installed. All of them
		// should be captured, without symbolic links being
		// removed. The dangling symbolic link should be made to
		// point to itself.
		jdk := func(libatkWrapperTarget string) testDirectoryNode {
			return directoryNode("java-21-openjdk-amd64", withDirectories(
				newTestDirectory(&testLeaves{
					Files: []*testFileNode{file("RELEASE")},
					Symlinks: []*testSymlinkNode{
						{Name: "docs", Target: "../../../share/doc/openjdk-21-jre-headless"},
						{Name: "release", Target: "RELEASE"},
					},
				}),
				directoryNode("lib", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "libatk-wrapper.so", Target: libatkWrapperTarget},
						{Name: "release", Target: "../release"},
						{Name: "security", Target: "../../../../../etc/java-21-openjdk/security"},
						{Name: "src.zip", Target: "../../openjdk-21/src.zip"},
					},
				})),
			))
		}
		usrLib := func(jvmDirectories []testDirectoryNode, libDirectories ...testDirectoryNode) testDirectoryNode {
			return directoryNode("lib", withDirectories(newTestDirectory(emptyLeaves),
				append(libDirectories, directoryNode("jvm", withDirectories(newTestDirectory(emptyLeaves), jvmDirectories...)))...,
			))
		}
		// Symbolic links contained in the JDK directory are
		// captured when following them, even though the JDK
		// directory itself is only partially captured.
		partialJDK := func(name, target string) testDirectoryNode {
			return directoryNode("java-21-openjdk-amd64", withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("lib", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{{Name: name, Target: target}},
				})),
			))
		}
		jdkPath := "/usr/lib/jvm/java-21-openjdk-amd64"
		value, err := compute(t, "copied_from_repo_platform/usr/lib/jvm/java-21-openjdk-amd64", map[string]hostPathValue{
			jdkPath: {
				rootDirectory: withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						usrLib([]testDirectoryNode{jdk("../../../x86_64-linux-gnu/jni/libatk-wrapper.so")}),
					)),
				),
			},
			jdkPath + "/docs": {
				rootDirectory: withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						usrLib([]testDirectoryNode{
							directoryNode("java-21-openjdk-amd64", newTestDirectory(&testLeaves{
								Symlinks: []*testSymlinkNode{
									{Name: "docs", Target: "../../../share/doc/openjdk-21-jre-headless"},
								},
							})),
						}),
						directoryNode("share", withDirectories(newTestDirectory(emptyLeaves),
							directoryNode("doc", withDirectories(newTestDirectory(emptyLeaves),
								directoryNode("openjdk-21-jre-headless", newTestDirectory(&testLeaves{
									Files: []*testFileNode{file("copyright")},
								})),
							)),
						)),
					)),
				),
			},
			// The path is dangling on the host. Only the
			// symbolic link and the directories leading up
			// to the missing component are captured.
			jdkPath + "/lib/libatk-wrapper.so": {
				rootDirectory: withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						usrLib(
							[]testDirectoryNode{
								partialJDK("libatk-wrapper.so", "../../../x86_64-linux-gnu/jni/libatk-wrapper.so"),
							},
							directoryNode("x86_64-linux-gnu", newTestDirectory(emptyLeaves)),
						),
					)),
				),
			},
			jdkPath + "/lib/security": {
				rootDirectory: withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("etc", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("java-21-openjdk", withDirectories(newTestDirectory(emptyLeaves),
							directoryNode("security", newTestDirectory(&testLeaves{
								Files: []*testFileNode{file("java.security")},
							})),
						)),
					)),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						usrLib([]testDirectoryNode{
							partialJDK("security", "../../../../../etc/java-21-openjdk/security"),
						}),
					)),
				),
			},
			jdkPath + "/lib/src.zip": {
				rootDirectory: withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						usrLib([]testDirectoryNode{
							partialJDK("src.zip", "../../openjdk-21/src.zip"),
							directoryNode("openjdk-21", newTestDirectory(&testLeaves{
								Files: []*testFileNode{file("src.zip")},
							})),
						}),
					)),
				),
			},
		})
		requireValue(t, value, err, withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("copied_from_repo_platform", withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("etc", withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("java-21-openjdk", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("security", newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("java.security")},
						})),
					)),
				)),
				directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
					usrLib(
						[]testDirectoryNode{
							jdk("libatk-wrapper.so"),
							directoryNode("openjdk-21", newTestDirectory(&testLeaves{
								Files: []*testFileNode{file("src.zip")},
							})),
						},
					),
					directoryNode("share", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("doc", withDirectories(newTestDirectory(emptyLeaves),
							directoryNode("openjdk-21-jre-headless", newTestDirectory(&testLeaves{
								Files: []*testFileNode{file("copyright")},
							})),
						)),
					)),
				)),
			)),
		))
	})

	t.Run("Cycle", func(t *testing.T) {
		// Symbolic links forming a cycle that spans multiple
		// captured paths should not cause paths to be requested
		// repeatedly.
		value, err := compute(t, "copied_from_repo_platform/a", map[string]hostPathValue{
			"/a": {
				rootDirectory: withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("a", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "x", Target: "../b"}},
					})),
				),
			},
			"/a/x": {
				rootDirectory: withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("a", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "x", Target: "../b"}},
					})),
					directoryNode("b", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "y", Target: "../a"}},
					})),
				),
			},
			"/b/y": {
				rootDirectory: withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("a", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "x", Target: "../b"}},
					})),
					directoryNode("b", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "y", Target: "../a"}},
					})),
				),
			},
		})
		requireValue(t, value, err, withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("copied_from_repo_platform", withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("a", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{{Name: "x", Target: "../b"}},
				})),
				directoryNode("b", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{{Name: "y", Target: "../a"}},
				})),
			)),
		))
	})

	t.Run("DotDotAfterSymlink", func(t *testing.T) {
		// ".." components in paths on the repo platform should
		// be resolved physically. As /lib is a symbolic link to
		// usr/lib, /lib/../bin/java refers to /usr/bin/java, not
		// /bin/java.
		value, err := compute(t, "copied_from_repo_platform/lib/../bin/java", map[string]hostPathValue{
			"/lib/../bin/java": {
				rootDirectory: withDirectories(
					newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "lib", Target: "usr/lib"}},
					}),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("bin", newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("java")},
						})),
						directoryNode("lib", newTestDirectory(emptyLeaves)),
					)),
				),
			},
		})
		requireValue(t, value, err, withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("copied_from_repo_platform", withDirectories(
				newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{{Name: "lib", Target: "usr/lib"}},
				}),
				directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("bin", newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("java")},
					})),
					directoryNode("lib", newTestDirectory(emptyLeaves)),
				)),
			)),
		))
	})

	t.Run("DotDotAfterDirectory", func(t *testing.T) {
		// ".." components following other components may cause
		// the target of a symbolic link to resolve to a location
		// above the root directory. On the repo platform this
		// resolves to the root directory itself. The target
		// should be rewritten, so that it does not escape
		// copied_from_repo_platform.
		value, err := compute(t, "copied_from_repo_platform/opt/foo", map[string]hostPathValue{
			"/opt/foo": {
				rootDirectory: withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("etc", newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("x")},
					})),
					directoryNode("opt", withDirectories(
						newTestDirectory(&testLeaves{
							Symlinks: []*testSymlinkNode{{Name: "foo", Target: "a/../../../etc/x"}},
						}),
						directoryNode("a", newTestDirectory(emptyLeaves)),
					)),
				),
			},
		})
		requireValue(t, value, err, withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("copied_from_repo_platform", withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("etc", newTestDirectory(&testLeaves{
					Files: []*testFileNode{file("x")},
				})),
				directoryNode("opt", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{{Name: "foo", Target: "../etc/x"}},
				})),
			)),
		))
	})

	t.Run("DotDotAfterDirectoryInsideRoot", func(t *testing.T) {
		// Even if ".." components following other components
		// don't cause the target to escape the root directory,
		// the target should be rewritten, so that the maximum
		// symlink escapement level remains bounded.
		value, err := compute(t, "copied_from_repo_platform/opt/foo", map[string]hostPathValue{
			"/opt/foo": {
				rootDirectory: withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("opt", withDirectories(
						newTestDirectory(&testLeaves{
							Files:    []*testFileNode{file("x")},
							Symlinks: []*testSymlinkNode{{Name: "foo", Target: "a/../x"}},
						}),
						directoryNode("a", newTestDirectory(emptyLeaves)),
					)),
				),
			},
		})
		requireValue(t, value, err, withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("copied_from_repo_platform", withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("opt", newTestDirectory(&testLeaves{
					Files:    []*testFileNode{file("x")},
					Symlinks: []*testSymlinkNode{{Name: "foo", Target: "x"}},
				})),
			)),
		))
	})

	t.Run("DotDotAfterDirectoryDangling", func(t *testing.T) {
		// If such a symbolic link is dangling, it should be
		// made to point to itself. This prevents it from
		// escaping copied_from_repo_platform, and from
		// resolving if files are merged into it later on.
		for _, target := range []string{
			// The final component does not exist.
			"a/../../../missing",
			// Resolution of the target fails before its
			// final component.
			"a/../../../missing/x",
		} {
			value, err := compute(t, "copied_from_repo_platform/opt/foo", map[string]hostPathValue{
				"/opt/foo": {
					rootDirectory: withDirectories(
						newTestDirectory(emptyLeaves),
						directoryNode("opt", withDirectories(
							newTestDirectory(&testLeaves{
								Symlinks: []*testSymlinkNode{{Name: "foo", Target: target}},
							}),
							directoryNode("a", newTestDirectory(emptyLeaves)),
						)),
					),
				},
			})
			requireValue(t, value, err, withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("copied_from_repo_platform", withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("opt", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{{Name: "foo", Target: "foo"}},
					})),
				)),
			))
		}
	})

	t.Run("AboveRootDirectory", func(t *testing.T) {
		for _, keyPath := range []string{
			"copied_from_repo_platform/..",
			"copied_from_repo_platform/usr/../../etc",
		} {
			_, err := compute(t, keyPath, nil)
			require.ErrorContains(t, err, "resolves to a location above the root directory of the repo platform", keyPath)
		}
	})

	t.Run("InvalidPath", func(t *testing.T) {
		// Keys must be in canonical form. In particular, they
		// may not have a trailing slash, as that would cause
		// the same path to be captured under multiple keys.
		for _, keyPath := range []string{
			"copied_from_repo_platform/",
			"copied_from_repo_platform/usr//lib",
			"copied_from_repo_platform/usr/./lib",
			"copied_from_repo_platform/etc/foo/",
			"copied_from_repo_platform/usr/lib/../bin/",
		} {
			_, err := compute(t, keyPath, nil)
			require.ErrorContains(t, err, "invalid path component", keyPath)
		}
	})

	t.Run("NamedRepoPlatform", func(t *testing.T) {
		// Paths in the fictive repo of a named repo platform
		// should be captured from that repo platform, and be
		// placed in that fictive repo.
		value, err := computeOnRepoPlatform(t, "macos", "copied_from_repo_platform.macos/usr/bin/java", map[string]hostPathValue{
			"/usr/bin/java": {
				rootDirectory: withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
						directoryNode("bin", newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("java")},
						})),
					)),
				),
			},
		})
		requireValue(t, value, err, withDirectories(newTestDirectory(emptyLeaves),
			directoryNode("copied_from_repo_platform.macos", withDirectories(newTestDirectory(emptyLeaves),
				directoryNode("usr", withDirectories(newTestDirectory(emptyLeaves),
					directoryNode("bin", newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("java")},
					})),
				)),
			)),
		))
	})

	t.Run("NonExistent", func(t *testing.T) {
		value, err := compute(t, "copied_from_repo_platform/missing", map[string]hostPathValue{
			"/missing": {rootDirectory: newTestDirectory(emptyLeaves)},
		})
		requireValue(t, value, err, newTestDirectory(emptyLeaves))
	})
}
