// Package nbt reads and writes Minecraft's NBT format.
//
// Strings are kept as the raw (modified UTF-8) bytes found in the file, so a
// decode and encode round trip never changes them.
package nbt

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
)

const (
	TagEnd byte = iota
	TagByte
	TagShort
	TagInt
	TagLong
	TagFloat
	TagDouble
	TagByteArray
	TagString
	TagList
	TagCompound
	TagIntArray
	TagLongArray
)

const maxDepth = 512

var ErrTruncated = errors.New("nbt: unexpected end of data")

// Compound is a decoded TAG_Compound.
type Compound map[string]any

// List is a decoded TAG_List. Type is kept so empty lists survive a round trip.
type List struct {
	Type  byte
	Items []any
}

// Doc is a decoded root tag together with the byte offsets of the top-level
// (or, before 1.18, "Level") long values, which lets callers patch them.
type Doc struct {
	Root  Compound
	Longs map[string]int // name -> offset of the 8 payload bytes
}

type reader struct {
	b     []byte
	p     int
	longs map[string]int
}

func (r *reader) need(n int) error {
	if n < 0 || len(r.b)-r.p < n {
		return ErrTruncated
	}
	return nil
}

func (r *reader) u8() (byte, error) {
	if err := r.need(1); err != nil {
		return 0, err
	}
	v := r.b[r.p]
	r.p++
	return v, nil
}

func (r *reader) i32() (int, error) {
	if err := r.need(4); err != nil {
		return 0, err
	}
	v := int32(binary.BigEndian.Uint32(r.b[r.p:]))
	r.p += 4
	return int(v), nil
}

func (r *reader) str() (string, error) {
	if err := r.need(2); err != nil {
		return "", err
	}
	n := int(binary.BigEndian.Uint16(r.b[r.p:]))
	r.p += 2
	if err := r.need(n); err != nil {
		return "", err
	}
	s := string(r.b[r.p : r.p+n])
	r.p += n
	return s, nil
}

func (r *reader) payload(t byte, depth int) (any, error) {
	if depth > maxDepth {
		return nil, errors.New("nbt: nested too deeply")
	}
	switch t {
	case TagByte:
		v, err := r.u8()
		return int8(v), err
	case TagShort:
		if err := r.need(2); err != nil {
			return nil, err
		}
		v := int16(binary.BigEndian.Uint16(r.b[r.p:]))
		r.p += 2
		return v, nil
	case TagInt:
		v, err := r.i32()
		return int32(v), err
	case TagLong, TagDouble:
		if err := r.need(8); err != nil {
			return nil, err
		}
		v := binary.BigEndian.Uint64(r.b[r.p:])
		r.p += 8
		if t == TagDouble {
			return math.Float64frombits(v), nil
		}
		return int64(v), nil
	case TagFloat:
		v, err := r.i32()
		return math.Float32frombits(uint32(int32(v))), err
	case TagByteArray:
		n, err := r.i32()
		if err != nil {
			return nil, err
		}
		if err := r.need(n); err != nil {
			return nil, err
		}
		v := append([]byte(nil), r.b[r.p:r.p+n]...)
		r.p += n
		return v, nil
	case TagString:
		return r.str()
	case TagIntArray:
		n, err := r.i32()
		if err != nil {
			return nil, err
		}
		if n < 0 || (len(r.b)-r.p)/4 < n {
			return nil, ErrTruncated
		}
		v := make([]int32, n)
		for i := range v {
			v[i] = int32(binary.BigEndian.Uint32(r.b[r.p+i*4:]))
		}
		r.p += n * 4
		return v, nil
	case TagLongArray:
		n, err := r.i32()
		if err != nil {
			return nil, err
		}
		if n < 0 || (len(r.b)-r.p)/8 < n {
			return nil, ErrTruncated
		}
		v := make([]int64, n)
		for i := range v {
			v[i] = int64(binary.BigEndian.Uint64(r.b[r.p+i*8:]))
		}
		r.p += n * 8
		return v, nil
	case TagList:
		et, err := r.u8()
		if err != nil {
			return nil, err
		}
		n, err := r.i32()
		if err != nil {
			return nil, err
		}
		if n <= 0 {
			return List{Type: et}, nil
		}
		if et == TagEnd || n > len(r.b)-r.p {
			return nil, ErrTruncated // every element takes at least one byte
		}
		l := List{Type: et, Items: make([]any, 0, min(n, 64))} // n may be nonsense
		for i := 0; i < n; i++ {
			v, err := r.payload(et, depth+1)
			if err != nil {
				return nil, err
			}
			l.Items = append(l.Items, v)
		}
		return l, nil
	case TagCompound:
		return r.compound(depth, "")
	}
	return nil, fmt.Errorf("nbt: unknown tag type %d", t)
}

func (r *reader) compound(depth int, parent string) (Compound, error) {
	c := Compound{}
	for {
		t, err := r.u8()
		if err != nil {
			return nil, err
		}
		if t == TagEnd {
			return c, nil
		}
		name, err := r.str()
		if err != nil {
			return nil, err
		}
		if t == TagLong && r.longs != nil && (depth == 0 || (depth == 1 && parent == "Level")) {
			r.longs[name] = r.p
		}
		var v any
		if t == TagCompound {
			if depth > maxDepth {
				return nil, errors.New("nbt: nested too deeply")
			}
			v, err = r.compound(depth+1, name)
		} else {
			v, err = r.payload(t, depth+1)
		}
		if err != nil {
			return nil, err
		}
		c[name] = v
	}
}

// Decode parses an uncompressed NBT document whose root is a compound.
func Decode(b []byte) (*Doc, error) {
	r := &reader{b: b, longs: map[string]int{}}
	t, err := r.u8()
	if err != nil {
		return nil, err
	}
	if t != TagCompound {
		return nil, fmt.Errorf("nbt: root is tag %d, not a compound", t)
	}
	if _, err := r.str(); err != nil {
		return nil, err
	}
	c, err := r.compound(0, "")
	if err != nil {
		return nil, err
	}
	return &Doc{Root: c, Longs: r.longs}, nil
}

func tagOf(v any) (byte, error) {
	switch v.(type) {
	case int8:
		return TagByte, nil
	case int16:
		return TagShort, nil
	case int32:
		return TagInt, nil
	case int64:
		return TagLong, nil
	case float32:
		return TagFloat, nil
	case float64:
		return TagDouble, nil
	case []byte:
		return TagByteArray, nil
	case string:
		return TagString, nil
	case List:
		return TagList, nil
	case Compound:
		return TagCompound, nil
	case []int32:
		return TagIntArray, nil
	case []int64:
		return TagLongArray, nil
	}
	return 0, fmt.Errorf("nbt: cannot encode %T", v)
}

func appendStr(b []byte, s string) ([]byte, error) {
	if len(s) > math.MaxUint16 {
		return nil, errors.New("nbt: string too long")
	}
	b = binary.BigEndian.AppendUint16(b, uint16(len(s)))
	return append(b, s...), nil
}

func appendPayload(b []byte, v any) ([]byte, error) {
	var err error
	switch v := v.(type) {
	case int8:
		return append(b, byte(v)), nil
	case int16:
		return binary.BigEndian.AppendUint16(b, uint16(v)), nil
	case int32:
		return binary.BigEndian.AppendUint32(b, uint32(v)), nil
	case int64:
		return binary.BigEndian.AppendUint64(b, uint64(v)), nil
	case float32:
		return binary.BigEndian.AppendUint32(b, math.Float32bits(v)), nil
	case float64:
		return binary.BigEndian.AppendUint64(b, math.Float64bits(v)), nil
	case []byte:
		b = binary.BigEndian.AppendUint32(b, uint32(len(v)))
		return append(b, v...), nil
	case string:
		return appendStr(b, v)
	case []int32:
		b = binary.BigEndian.AppendUint32(b, uint32(len(v)))
		for _, x := range v {
			b = binary.BigEndian.AppendUint32(b, uint32(x))
		}
		return b, nil
	case []int64:
		b = binary.BigEndian.AppendUint32(b, uint32(len(v)))
		for _, x := range v {
			b = binary.BigEndian.AppendUint64(b, uint64(x))
		}
		return b, nil
	case List:
		b = append(b, v.Type)
		b = binary.BigEndian.AppendUint32(b, uint32(len(v.Items)))
		for _, it := range v.Items {
			t, err := tagOf(it)
			if err != nil {
				return nil, err
			}
			if t != v.Type {
				return nil, fmt.Errorf("nbt: tag %d inside a list of %d", t, v.Type)
			}
			if b, err = appendPayload(b, it); err != nil {
				return nil, err
			}
		}
		return b, nil
	case Compound:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			t, err := tagOf(v[k])
			if err != nil {
				return nil, err
			}
			b = append(b, t)
			if b, err = appendStr(b, k); err != nil {
				return nil, err
			}
			if b, err = appendPayload(b, v[k]); err != nil {
				return nil, err
			}
		}
		return append(b, TagEnd), nil
	}
	_, err = tagOf(v)
	return nil, err
}

// Encode writes a root compound with an empty name.
func Encode(c Compound) ([]byte, error) {
	return appendPayload([]byte{TagCompound, 0, 0}, c)
}

// Unwrap undoes the {"": value} wrapper that newer versions of Minecraft put
// around the elements of a list whose elements have different types.
func Unwrap(v any) any {
	if c, ok := v.(Compound); ok && len(c) == 1 {
		if inner, ok := c[""]; ok {
			return inner
		}
	}
	return v
}

// Str, Int, Sub and Items fetch typed values, with zero values when missing.
func (c Compound) Str(names ...string) string {
	for _, n := range names {
		if s, ok := c[n].(string); ok {
			return s
		}
	}
	return ""
}

func (c Compound) Sub(names ...string) Compound {
	for _, n := range names {
		if s, ok := c[n].(Compound); ok {
			return s
		}
	}
	return nil
}

func (c Compound) Items(names ...string) []any {
	for _, n := range names {
		if l, ok := c[n].(List); ok {
			return l.Items
		}
	}
	return nil
}

// Int converts any integer tag.
func Int(v any) (int, bool) {
	switch v := v.(type) {
	case int8:
		return int(v), true
	case int16:
		return int(v), true
	case int32:
		return int(v), true
	case int64:
		return int(v), true
	}
	return 0, false
}

func (c Compound) Int(names ...string) int {
	for _, n := range names {
		if i, ok := Int(c[n]); ok {
			return i
		}
	}
	return 0
}
