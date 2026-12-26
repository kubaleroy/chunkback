package store

import (
	"encoding/binary"
	"errors"
)

// A delta describes a blob as pieces copied from an earlier version of the
// same data plus the bytes that are new. The format is a list of operations,
// each a varint n: n&1 == 1 copies n>>1 bytes from the varint offset that
// follows, n&1 == 0 inserts the n>>1 bytes that follow.

const (
	seedLen  = 12
	hashBits = 16
)

func seed(b []byte) uint32 {
	x := binary.LittleEndian.Uint64(b) * 0x9E3779B185EBCA87
	x ^= uint64(binary.LittleEndian.Uint32(b[8:])) * 0xC2B2AE3D27D4EB4F
	return uint32(x >> (64 - hashBits))
}

func makeDelta(base, target []byte) []byte {
	out := make([]byte, 0, len(target)/8+64)
	insert := func(b []byte) {
		if len(b) > 0 {
			out = binary.AppendUvarint(out, uint64(len(b))<<1)
			out = append(out, b...)
		}
	}
	if len(base) < seedLen || len(target) < seedLen {
		insert(target)
		return out
	}
	var table [1 << hashBits]int32 // position+1 in base
	for i := len(base) - seedLen; i >= 0; i-- {
		table[seed(base[i:])] = int32(i + 1)
	}
	match := func(b, t int) int {
		n := 0
		for b+n < len(base) && t+n < len(target) && base[b+n] == target[t+n] {
			n++
		}
		return n
	}
	lit, i, shift := 0, 0, 0
	for i+seedLen <= len(target) {
		// Most edits do not move the data after them, so the position that
		// continues the previous match is tried first.
		pos, n := i+shift, 0
		if pos >= 0 && pos < len(base) {
			n = match(pos, i)
		}
		if n < 32 {
			if c := int(table[seed(target[i:])]) - 1; c >= 0 {
				if m := match(c, i); m > n {
					pos, n = c, m
				}
			}
		}
		if n < seedLen {
			i++
			continue
		}
		for i > lit && pos > 0 && base[pos-1] == target[i-1] {
			i, pos, n = i-1, pos-1, n+1
		}
		insert(target[lit:i])
		out = binary.AppendUvarint(out, uint64(n)<<1|1)
		out = binary.AppendUvarint(out, uint64(pos))
		shift = pos - i
		i += n
		lit = i
	}
	insert(target[lit:])
	return out
}

var errDelta = errors.New("damaged delta")

func applyDelta(base, delta []byte, size int) ([]byte, error) {
	out := make([]byte, 0, size)
	for len(delta) > 0 {
		op, k := binary.Uvarint(delta)
		if k <= 0 {
			return nil, errDelta
		}
		delta = delta[k:]
		n := op >> 1
		if n > uint64(size-len(out)) {
			return nil, errDelta
		}
		if op&1 == 0 {
			if n > uint64(len(delta)) {
				return nil, errDelta
			}
			out = append(out, delta[:n]...)
			delta = delta[n:]
			continue
		}
		off, k := binary.Uvarint(delta)
		if k <= 0 || off > uint64(len(base)) || n > uint64(len(base))-off {
			return nil, errDelta
		}
		delta = delta[k:]
		out = append(out, base[off:off+n]...)
	}
	if len(out) != size {
		return nil, errDelta
	}
	return out, nil
}
