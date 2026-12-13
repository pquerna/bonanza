package analysis

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"

	"github.com/buildbarn/bb-storage/pkg/util"
)

var runEnvironmentInfoProviderIdentifier = util.Must(label.NewCanonicalStarlarkIdentifier("@@builtins_core+//:exports.bzl%RunEnvironmentInfo"))

// encodeTest extracts the properties that are needed to execute a
// test from the provider instances returned by a test rule.
func (tc *targetContext[TReference, TMetadata]) encodeTest(
	thread *eval.Thread,
	providerInstances []*model_starlark.Struct[TReference, TMetadata],
	test model_starlark_pb.RuleTarget_TestView,
	patcher *model_core.ReferencePatcher[TMetadata],
) (protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView], error) {
	encodedTest := (&model_analysis_pb.ConfiguredTarget_Value_TestBuilder{}).
		SetSize(test.GetSize()).
		SetTimeout(test.GetTimeout())
	for _, providerInstance := range providerInstances {
		providerIdentifier, err := providerInstance.GetProviderIdentifier()
		if err != nil {
			return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, err
		}
		switch providerIdentifier {
		case defaultInfoProviderIdentifier:
			filesToRun, err := providerInstance.Attr(thread, "files_to_run")
			if err != nil {
				return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, fmt.Errorf("failed to obtain files to run of test: %w", err)
			}
			filesToRunStruct, ok := filesToRun.(*model_starlark.Struct[TReference, TMetadata])
			if !ok {
				return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, errors.New("files_to_run of DefaultInfo is not a struct")
			}
			encodedFilesToRun, executable, err := tc.newFilesToRunProviderFromStruct(thread, filesToRunStruct)
			if err != nil {
				return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, fmt.Errorf("failed to encode files to run of test: %w", err)
			}
			// Leave files_to_run unset if the test has no
			// executable, so that it can still be built.
			// TestResult reports the error.
			if executable == nil {
				encodedFilesToRun.Discard()
			} else {
				encodedTest.SetFilesToRun(encodedFilesToRun.Merge(patcher).Build())
			}
		case runEnvironmentInfoProviderIdentifier:
			environment, err := providerInstance.Attr(thread, "environment")
			if err != nil {
				return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, fmt.Errorf("failed to obtain environment of RunEnvironmentInfo: %w", err)
			}
			environmentDict, ok := environment.(eval.Dict)
			if !ok {
				return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, errors.New("environment of RunEnvironmentInfo is not a dict")
			}
			variables := map[string]string{}
			var errIter error
			for name, value := range environmentDict.Items(thread, &errIter) {
				nameStr, ok1, err1 := eval.AsString(thread, name)
				valueStr, ok2, err2 := eval.AsString(thread, value)
				if err := errors.Join(err1, err2); err != nil {
					return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, err
				}
				if !ok1 || !ok2 {
					return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, errors.New("environment of RunEnvironmentInfo must map strings to strings")
				}
				variables[nameStr] = valueStr
			}
			if errIter != nil {
				return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, errIter
			}
			encodedVariables := make([]protorecord.Built[model_command_pb.EnvironmentVariableView], 0, len(variables))
			for _, name := range slices.Sorted(maps.Keys(variables)) {
				encodedVariables = append(encodedVariables, (&model_command_pb.EnvironmentVariableBuilder{}).
					SetName(name).
					SetValue(model_command.NewPlainStringTemplate(variables[name])).
					Build())
			}
			encodedTest.SetEnvironment(protorecord.BuildRepeatedMessage(encodedVariables...))
		}
	}

	execGroups := tc.namedExecGroups.Message
	execGroupIndex, ok := sort.Find(
		execGroups.Len(),
		func(i int) int { return strings.Compare("test", execGroups.At(i).GetName()) },
	)
	if !ok {
		return protorecord.Built[model_analysis_pb.ConfiguredTarget_Value_TestView]{}, errors.New("test rule does not have a \"test\" execution group")
	}
	encodedTest.SetPlatformPkixPublicKey(tc.execGroups[execGroupIndex].platformPkixPublicKey)
	return encodedTest.Build(), nil
}
