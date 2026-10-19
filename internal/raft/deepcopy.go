package raft

import "reflect"

// deepCopy returns a copy of v that shares no mutable memory (maps, slices,
// pointers) with it. Struct values are first copied whole, so unexported
// fields such as time.Time's carry over unchanged; their exported fields are
// then copied recursively. Interface, func and chan values would be copied
// shallowly — ClusterState contains none, which TestClusterStateDeepCopyable
// enforces so a future field cannot silently become shared.
func deepCopy[T any](v T) T {
	src := reflect.ValueOf(&v).Elem()
	dst := reflect.New(src.Type()).Elem()
	copyValue(dst, src)
	return dst.Interface().(T)
}

func copyValue(dst, src reflect.Value) {
	switch src.Kind() {
	case reflect.Map:
		if src.IsNil() {
			return
		}
		m := reflect.MakeMapWithSize(src.Type(), src.Len())
		elem := src.Type().Elem()
		iter := src.MapRange()
		for iter.Next() {
			val := reflect.New(elem).Elem()
			copyValue(val, iter.Value())
			m.SetMapIndex(iter.Key(), val) // keys are comparable values; no shared state
		}
		dst.Set(m)
	case reflect.Slice:
		if src.IsNil() {
			return
		}
		s := reflect.MakeSlice(src.Type(), src.Len(), src.Len())
		for i := 0; i < src.Len(); i++ {
			copyValue(s.Index(i), src.Index(i))
		}
		dst.Set(s)
	case reflect.Pointer:
		if src.IsNil() {
			return
		}
		p := reflect.New(src.Type().Elem())
		copyValue(p.Elem(), src.Elem())
		dst.Set(p)
	case reflect.Struct:
		dst.Set(src)
		for i := 0; i < src.NumField(); i++ {
			if src.Type().Field(i).IsExported() {
				copyValue(dst.Field(i), src.Field(i))
			}
		}
	case reflect.Array:
		for i := 0; i < src.Len(); i++ {
			copyValue(dst.Index(i), src.Index(i))
		}
	default:
		dst.Set(src)
	}
}
