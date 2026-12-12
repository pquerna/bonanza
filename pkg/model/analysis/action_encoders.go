package analysis

import (
	"context"

	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	"bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"
)

func (baseComputer[TReference, TMetadata]) ComputeActionEncodersValue(ctx context.Context, key model_analysis_pb.ActionEncoders_KeyView, e ActionEncodersEnvironment[TReference, TMetadata]) (PatchedActionEncodersValue[TMetadata], error) {
	buildSpecification := e.GetBuildSpecificationValue(&model_analysis_pb.BuildSpecification_KeyBuilder{})
	if !buildSpecification.IsSet() {
		return PatchedActionEncodersValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	patcher := model_core.NewReferencePatcher[TMetadata]()
	value := &model_analysis_pb.ActionEncoders_ValueBuilder{}
	value.SetActionEncoders(model_core.Patch(e, model_core.Nested(buildSpecification, buildSpecification.Message.GetActionEncoders())).Merge(patcher))
	return model_core.NewPatchedMessage(value, patcher), nil
}

// ActionReaders contains ObjectReaders that can be used to follow
// references to objects that are encoded using the action encoders that
// are part of the BuildSpecification.
type ActionReaders[TReference any] struct {
	CommandAction                  model_parser.MessageObjectReader[TReference, model_command_pb.ActionView]
	CommandEnvironmentVariableList model_parser.MessageObjectReader[TReference, list_pb.ListView[model_command_pb.EnvironmentVariableListView]]
	CommandResult                  model_parser.MessageObjectReader[TReference, model_command_pb.ResultView]

	FetchEvent  model_parser.MessageObjectReader[TReference, model_fetch_pb.EventView]
	FetchResult model_parser.MessageObjectReader[TReference, model_fetch_pb.ResultView]
}

// ActionWriters contains MessageObjectWriters that can be used to
// create objects that are encoded using the action encoders that are
// part of the BuildSpecification.
type ActionWriters[TMetadata model_core.ReferenceMetadata] struct {
	CommandAction  model_core.MessageObjectWriter[TMetadata, model_command_pb.ActionView]
	CommandCommand model_core.MessageObjectWriter[TMetadata, model_command_pb.CommandView]
	CommandResult  model_core.MessageObjectWriter[TMetadata, model_command_pb.ResultView]

	FetchAction model_core.MessageObjectWriter[TMetadata, model_fetch_pb.ActionView]
}

// ActionEncoders contains the encoder that needs to be used to create
// objects belonging to actions, and readers and writers for accessing
// and creating such objects. All of them are derived from the action
// encoders that are part of the BuildSpecification.
type ActionEncoders[TReference any, TMetadata model_core.ReferenceMetadata] struct {
	Encoder model_encoding.DeterministicBinaryEncoder
	Readers ActionReaders[TReference]
	Writers ActionWriters[TMetadata]
}

func (c *baseComputer[TReference, TMetadata]) ComputeActionEncodersObject(value model_core.Message[model_analysis_pb.ActionEncoders_ValueView, TReference]) (*ActionEncoders[TReference, TMetadata], error) {
	actionEncoder, err := c.binaryEncoderFactory.NewDeterministicBinaryEncoder(
		value.Message.GetActionEncoders(),
		uint32(c.referenceFormat.GetMaximumObjectSizeBytes()),
	)
	if err != nil {
		return nil, err
	}
	encodedObjectParser := model_parser.NewEncodedObjectParser[TReference](actionEncoder)
	return &ActionEncoders[TReference, TMetadata]{
		Encoder: actionEncoder,
		Readers: ActionReaders[TReference]{
			CommandAction: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, model_command_pb.ActionView](),
				),
			),
			CommandEnvironmentVariableList: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_command_pb.EnvironmentVariableListView]](),
				),
			),
			CommandResult: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, model_command_pb.ResultView](),
				),
			),

			FetchEvent: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, model_fetch_pb.EventView](),
				),
			),
			FetchResult: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, model_fetch_pb.ResultView](),
				),
			),
		},
		Writers: ActionWriters[TMetadata]{
			CommandAction:  model_core.NewMessageObjectWriter[TMetadata, model_command_pb.ActionView](c.referenceFormat, actionEncoder),
			CommandCommand: model_core.NewMessageObjectWriter[TMetadata, model_command_pb.CommandView](c.referenceFormat, actionEncoder),
			CommandResult:  model_core.NewMessageObjectWriter[TMetadata, model_command_pb.ResultView](c.referenceFormat, actionEncoder),

			FetchAction: model_core.NewMessageObjectWriter[TMetadata, model_fetch_pb.ActionView](c.referenceFormat, actionEncoder),
		},
	}, nil
}
