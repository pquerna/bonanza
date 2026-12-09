package starlark_test

import (
	"testing"

	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	model_starlark "bonanza.build/pkg/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

func TestLabelStrAndRepr(t *testing.T) {
	// As in Bazel, str() of a label yields the label itself, while
	// repr() yields an expression that constructs it. Labels
	// contained in other values are formatted using repr().
	_, err := execBzlFile(
		newTestThread(t),
		util.Must(label.NewCanonicalLabel("@@main+//:test.bzl")),
		`
def check(got, want):
    if got != want:
        fail("got %r, want %r" % (got, want))

def test():
    check(str(l), "@@rules+//foo:bar")
    check(repr(l), 'Label("@@rules+//foo:bar")')
    check("%s" % l, "@@rules+//foo:bar")
    check("%r" % l, 'Label("@@rules+//foo:bar")')
    check("{}".format(l), "@@rules+//foo:bar")
    check(str([l]), '[Label("@@rules+//foo:bar")]')

test()
`,
		map[string]eval.Value{
			"l": model_starlark.NewLabel[object.LocalReference, model_core.CreatedObjectTree](util.Must(label.NewResolvedLabel("@@rules+//foo:bar"))),
		},
	)
	require.NoError(t, err)
}

func TestLabelWorkspaceName(t *testing.T) {
	testCases := []struct {
		name              string
		rawLabel          string
		wantWorkspaceName string
	}{
		{
			name:              "ExternalCanonical",
			rawLabel:          "@@rules+//foo:bar",
			wantWorkspaceName: "rules+",
		},
		{
			name:              "MainRepo",
			rawLabel:          "@@main+//foo:bar",
			wantWorkspaceName: "main+",
		},
		{
			name:              "ModuleExtension",
			rawLabel:          "@@rules_rust+++crates__foo//:bar",
			wantWorkspaceName: "rules_rust+++crates__foo",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			l := model_starlark.NewLabel[object.LocalReference, model_core.CreatedObjectTree](util.Must(label.NewResolvedLabel(tc.rawLabel)))
			_, err := execBzlFile(
				newTestThread(t),
				util.Must(label.NewCanonicalLabel("@@main+//:test.bzl")),
				`
def check(got, want):
    if got != want:
        fail("got %r, want %r" % (got, want))

def test():
    check(l.workspace_name, want)
    check(l.workspace_name, l.repo_name)
    if "workspace_name" not in dir(l):
        fail("workspace_name not in dir(l)")

test()
`,
				map[string]eval.Value{
					"l":    l,
					"want": eval.String(tc.wantWorkspaceName),
				},
			)
			require.NoError(t, err)
		})
	}

	t.Run("UnresolvedLabelError", func(t *testing.T) {
		l := model_starlark.NewLabel[object.LocalReference, model_core.CreatedObjectTree](util.Must(label.NewResolvedLabel("@@[repo does not exist]//foo:bar")))
		_, err := execBzlFile(
			newTestThread(t),
			util.Must(label.NewCanonicalLabel("@@main+//:test.bzl")),
			`l.workspace_name`,
			map[string]eval.Value{"l": l},
		)
		require.ErrorContains(t, err, "repo does not exist")
	})
}
