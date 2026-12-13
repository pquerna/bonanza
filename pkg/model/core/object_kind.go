package core

import (
	"reflect"
	"sync"
	"unique"

	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
)

// ObjectKind describes what an object contains, such as the type of
// the message stored in it. Writers attach it to the objects they
// create, so that capturers can report metrics on the objects they
// store, broken down by kind.
//
// ObjectKinds are interned, meaning that they are cheap to copy,
// compare and use as map keys. The zero value denotes objects of an
// unknown kind.
type ObjectKind struct {
	name unique.Handle[string]
}

// NewObjectKind creates an ObjectKind with a given name. As creating an
// ObjectKind requires interning its name, it should be called once,
// instead of every time an object is created.
func NewObjectKind(name string) ObjectKind {
	return ObjectKind{name: unique.Make(name)}
}

// String returns the name of the ObjectKind, or "unknown" for the zero
// value.
func (k ObjectKind) String() string {
	if k == (ObjectKind{}) {
		return "unknown"
	}
	return k.name.Value()
}

var messageObjectKinds sync.Map

// MessageObjectKind returns the ObjectKind of objects containing a
// message of a given type, named after the message type (e.g.,
// "bonanza.model.command.Action"). The name is computed once per
// type.
func MessageObjectKind[TView messagetype.TemplateArgument[TView]]() ObjectKind {
	t := reflect.TypeFor[TView]()
	if kind, ok := messageObjectKinds.Load(t); ok {
		return kind.(ObjectKind)
	}
	var view TView
	kind, _ := messageObjectKinds.LoadOrStore(t, NewObjectKind(messagetype.Name(view.Type())))
	return kind.(ObjectKind)
}
