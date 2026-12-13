package analysis

import (
	"fmt"
	"maps"
	"slices"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/unpack"
	"bonanza.build/pkg/storage/object"
)

type templateDictEntry[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	literal []byte
	joined  *argsAdd[TReference, TMetadata]
}

// templateDict holds substitutions for ctx.actions.expand_template().
type templateDict[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	entries map[string]templateDictEntry[TReference, TMetadata]
}

var _ eval.HasAttrs = (*templateDict[object.LocalReference, model_core.ReferenceMetadata])(nil)

func newTemplateDict[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	if err := eval.UnpackArgs(thread, b.Name(), args); err != nil {
		return nil, err
	}
	return &templateDict[TReference, TMetadata]{
		entries: map[string]templateDictEntry[TReference, TMetadata]{},
	}, nil
}

func (templateDict[TReference, TMetadata]) Repr(_ *eval.Thread, p *eval.Printer) error {
	p.WriteString("<TemplateDict>")
	return nil
}

func (templateDict[TReference, TMetadata]) Type() string {
	return "TemplateDict"
}

func (templateDict[TReference, TMetadata]) Truth(*eval.Thread) (bool, error) {
	return true, nil
}

func (td *templateDict[TReference, TMetadata]) Attr(_ *eval.Thread, name string) (eval.Value, error) {
	switch name {
	case "add":
		return eval.NewBuiltin("TemplateDict.add", td.doAdd), nil
	case "add_joined":
		return eval.NewBuiltin("TemplateDict.add_joined", td.doAddJoined), nil
	default:
		return nil, eval.NoSuchAttrError{Value: td, Name: name}
	}
}

var templateDictAttrNames = []string{
	"add",
	"add_joined",
}

func (templateDict[TReference, TMetadata]) AttrNames(*eval.Thread) ([]string, error) {
	return templateDictAttrNames, nil
}

func (td *templateDict[TReference, TMetadata]) add(key string, entry templateDictEntry[TReference, TMetadata]) error {
	if _, ok := td.entries[key]; ok {
		return fmt.Errorf("duplicate substitution key %q", key)
	}
	td.entries[key] = entry
	return nil
}

func (td *templateDict[TReference, TMetadata]) doAdd(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	var key string
	var value []byte
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"key", unpack.Bind(&key, unpack.String),
		"value", unpack.Bind(&value, unpack.Bytes),
	); err != nil {
		return nil, err
	}
	if err := td.add(key, templateDictEntry[TReference, TMetadata]{literal: value}); err != nil {
		return nil, err
	}
	return td, nil
}

func (td *templateDict[TReference, TMetadata]) doAddJoined(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	if len(args.Positional) > 2 {
		return nil, fmt.Errorf("%s: got %d positional arguments, want at most 2", b.Name(), len(args.Positional))
	}
	var key, joinWith string
	var values *model_starlark.Depset[TReference, TMetadata]
	formatJoined := "%s"
	// Unlike Bazel, we accept closures regardless of allow_closure to
	// match Args.add_joined().
	allowClosure := false
	add := &argsAdd[TReference, TMetadata]{formatEach: "%s"}
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"key", unpack.Bind(&key, unpack.String),
		"values", unpack.Bind(&values, unpack.Type[*model_starlark.Depset[TReference, TMetadata]]("depset")),
		"join_with", unpack.Bind(&joinWith, unpack.String),
		"map_each", unpack.Bind(&add.mapEach, unpack.Type[eval.Function]("function")),
		"uniquify?", unpack.Bind(&add.uniquify, unpack.Bool),
		"format_joined?", unpack.Bind(&formatJoined, unpack.IfNotNone(unpack.String)),
		"allow_closure?", unpack.Bind(&allowClosure, unpack.Bool),
	); err != nil {
		return nil, err
	}
	if _, _, err := splitArgsTemplate(formatJoined); err != nil {
		return nil, fmt.Errorf("invalid value for format_joined %q: %w", formatJoined, err)
	}
	add.values = values
	add.setStyle = func(leaf *model_analysis_pb.Args_AddBuilder) {
		leaf.SetJoined((&model_analysis_pb.Args_Add_JoinedBuilder{}).SetJoinWith(joinWith).SetFormatJoined(formatJoined).Build())
	}
	if err := td.add(key, templateDictEntry[TReference, TMetadata]{joined: add}); err != nil {
		return nil, err
	}
	return td, nil
}

// encode folds the simple substitutions into the same keyed collection before
// encoding substitutions in key order.
func (td *templateDict[TReference, TMetadata]) encode(
	thread *eval.Thread,
	options *model_starlark.ValueEncodingOptions[TReference, TMetadata],
	patcher *model_core.ReferencePatcher[TMetadata],
	simple map[string][]byte,
) ([]protorecord.Built[model_analysis_pb.TargetOutputDefinition_ExpandTemplate_SubstitutionView], error) {
	dict := templateDict[TReference, TMetadata]{
		entries: make(map[string]templateDictEntry[TReference, TMetadata], len(simple)),
	}
	if td != nil {
		maps.Copy(dict.entries, td.entries)
	}
	for _, key := range slices.Sorted(maps.Keys(simple)) {
		if err := dict.add(key, templateDictEntry[TReference, TMetadata]{literal: simple[key]}); err != nil {
			return nil, err
		}
	}

	substitutions := make([]protorecord.Built[model_analysis_pb.TargetOutputDefinition_ExpandTemplate_SubstitutionView], 0, len(dict.entries))
	for _, key := range slices.Sorted(maps.Keys(dict.entries)) {
		entry := dict.entries[key]
		substitution := (&model_analysis_pb.TargetOutputDefinition_ExpandTemplate_SubstitutionBuilder{}).
			SetNeedle([]byte(key))
		if entry.joined == nil {
			substitution.SetReplacement(entry.literal)
		} else {
			joined, err := entry.joined.encode(thread, nil, options, patcher)
			if err != nil {
				return nil, fmt.Errorf("failed to encode substitution %q: %w", key, err)
			}
			substitution.SetJoined(joined.Build())
		}
		substitutions = append(substitutions, substitution.Build())
	}
	return substitutions, nil
}
