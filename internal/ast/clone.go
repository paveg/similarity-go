package ast

import (
	"go/ast"
	"reflect"
)

// sharedTypes are kept by reference when cloning: an Object or Scope describes what a
// name resolves to, is only read during normalization, and points back into the tree.
//
//nolint:gochecknoglobals,staticcheck // fixed lookup table; normalization reads Ident.Obj
var sharedTypes = map[reflect.Type]bool{
	reflect.TypeFor[*ast.Object](): true,
	reflect.TypeFor[*ast.Scope]():  true,
}

// cloneNode returns a deep copy of an AST node. Every node, slice and interface value is
// copied; Objects and Scopes are shared.
func cloneNode[T ast.Node](node T) T {
	clone, _ := cloneValue(reflect.ValueOf(node)).Interface().(T)
	return clone
}

func cloneValue(v reflect.Value) reflect.Value {
	switch v.Kind() { //nolint:exhaustive // every other kind is a plain value, copied as is
	case reflect.Pointer:
		if v.IsNil() || sharedTypes[v.Type()] {
			return v
		}

		out := reflect.New(v.Type().Elem())
		out.Elem().Set(cloneValue(v.Elem()))

		return out
	case reflect.Interface:
		if v.IsNil() {
			return v
		}

		out := reflect.New(v.Type()).Elem()
		out.Set(cloneValue(v.Elem()))

		return out
	case reflect.Slice:
		if v.IsNil() {
			return v
		}

		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := range v.Len() {
			out.Index(i).Set(cloneValue(v.Index(i)))
		}

		return out
	case reflect.Struct:
		out := reflect.New(v.Type()).Elem()
		for i := range v.NumField() {
			out.Field(i).Set(cloneValue(v.Field(i)))
		}

		return out
	default:
		return v
	}
}
