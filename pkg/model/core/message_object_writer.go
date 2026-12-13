package core

import (
	"context"

	"bonanza.build/pkg/encoding/protorecord"
	model_encoding "bonanza.build/pkg/model/encoding"
	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	"bonanza.build/pkg/storage/object"
)

// MessageObjectWriter creates objects containing messages of a given
// type, encoding them deterministically. It is the counterpart of
// MessageObjectReader: a writer is created once for a given message
// type and encoder, after which it can be used to create any number of
// objects.
//
// Objects created by the writer are labeled with an ObjectKind derived
// from the message type, which capturers may use to report metrics.
type MessageObjectWriter[TMetadata ReferenceMetadata, TView any] struct {
	referenceFormat object.ReferenceFormat
	encoder         model_encoding.DeterministicBinaryEncoder
	kind            ObjectKind
}

// NewMessageObjectWriter creates a MessageObjectWriter for messages of
// type TView, which uses the provided encoder.
func NewMessageObjectWriter[
	TMetadata ReferenceMetadata,
	TView messagetype.TemplateArgument[TView],
](
	referenceFormat object.ReferenceFormat,
	encoder model_encoding.DeterministicBinaryEncoder,
) MessageObjectWriter[TMetadata, TView] {
	return MessageObjectWriter[TMetadata, TView]{
		referenceFormat: referenceFormat,
		encoder:         encoder,
		kind:            MessageObjectKind[TView](),
	}
}

// EncodeObject marshals and encodes a message, returning the resulting
// object without capturing it. This can be used if the object needs to
// be inspected before it is captured.
func (w MessageObjectWriter[TMetadata, TView]) EncodeObject(m PatchedMessage[protorecord.Built[TView], TMetadata]) (Decodable[CreatedObject[TMetadata]], error) {
	createdObject, err := marshalAndEncodeDeterministic(m, w.referenceFormat, w.encoder)
	if err != nil {
		return Decodable[CreatedObject[TMetadata]]{}, err
	}
	createdObject.Value.Kind = w.kind
	return createdObject, nil
}

// WriteObject marshals and encodes a message, and captures the
// resulting object. The metadata entry that is returned can be passed
// to ReferencePatcher.AddDecodableReference() to let another message
// refer to the object.
func (w MessageObjectWriter[TMetadata, TView]) WriteObject(
	ctx context.Context,
	capturer CreatedObjectCapturer[TMetadata],
	m PatchedMessage[protorecord.Built[TView], TMetadata],
) (Decodable[MetadataEntry[TMetadata]], error) {
	createdObject, err := w.EncodeObject(m)
	if err != nil {
		return Decodable[MetadataEntry[TMetadata]]{}, err
	}
	metadataEntry, err := createdObject.Value.Capture(ctx, capturer)
	if err != nil {
		return Decodable[MetadataEntry[TMetadata]]{}, err
	}
	return CopyDecodable(createdObject, metadataEntry), nil
}

// KeyedMessageObjectWriter creates objects containing messages of a
// given type, encoding them using decoding parameters that are
// provided by the caller. This is needed when the decoding parameters
// of an object must be derivable from something other than its
// contents, as is the case for objects referenced by tags.
type KeyedMessageObjectWriter[TMetadata ReferenceMetadata, TView any] struct {
	referenceFormat object.ReferenceFormat
	encoder         model_encoding.KeyedBinaryEncoder
	kind            ObjectKind
}

// NewKeyedMessageObjectWriter creates a KeyedMessageObjectWriter for
// messages of type TView, which uses the provided encoder.
func NewKeyedMessageObjectWriter[
	TMetadata ReferenceMetadata,
	TView messagetype.TemplateArgument[TView],
](
	referenceFormat object.ReferenceFormat,
	encoder model_encoding.KeyedBinaryEncoder,
) KeyedMessageObjectWriter[TMetadata, TView] {
	return KeyedMessageObjectWriter[TMetadata, TView]{
		referenceFormat: referenceFormat,
		encoder:         encoder,
		kind:            MessageObjectKind[TView](),
	}
}

// EncodeObject marshals and encodes a message using the provided
// decoding parameters, returning the resulting object without capturing
// it.
func (w KeyedMessageObjectWriter[TMetadata, TView]) EncodeObject(m PatchedMessage[protorecord.Built[TView], TMetadata], decodingParameters []byte) (CreatedObject[TMetadata], error) {
	createdObject, err := marshalAndEncodeKeyed(m, w.referenceFormat, w.encoder, decodingParameters)
	if err != nil {
		return CreatedObject[TMetadata]{}, err
	}
	createdObject.Kind = w.kind
	return createdObject, nil
}

// WriteObject marshals and encodes a message using the provided
// decoding parameters, and captures the resulting object.
func (w KeyedMessageObjectWriter[TMetadata, TView]) WriteObject(
	ctx context.Context,
	capturer CreatedObjectCapturer[TMetadata],
	m PatchedMessage[protorecord.Built[TView], TMetadata],
	decodingParameters []byte,
) (MetadataEntry[TMetadata], error) {
	createdObject, err := w.EncodeObject(m, decodingParameters)
	if err != nil {
		return MetadataEntry[TMetadata]{}, err
	}
	return createdObject.Capture(ctx, capturer)
}
