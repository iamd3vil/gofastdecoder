package fastcore

// String/byte-vector operators: delta (§6.3.7.3/.4) and tail (§6.3.8). These
// work on byte sequences — for ASCII the bytes are 7-bit characters, for
// Unicode/byte-vector they are raw 8-bit bytes. The combine logic is identical
// across them; only the wire representation of the appended part differs.

// BytesKind selects the wire representation for a byte-like field decoded by
// DecodeBytes: ASCII string entity vs length-prefixed byte vector (also used
// for Unicode, whose wire form is a UTF-8 byte vector).
type BytesKind uint8

const (
	ASCIIKind BytesKind = iota
	ByteVectorKind
)

// readBytesValue reads one mandatory/nullable byte-like value per kind. The
// returned slice aliases the input buffer (byte vector) or the reader's scratch
// (ASCII) and is only valid until the next read; callers that retain it copy.
func (r *Reader) readBytesValue(kind BytesKind, optional bool) (val []byte, null bool, err error) {
	switch kind {
	case ASCIIKind:
		return r.readASCIIBytes(optional)
	default: // ByteVectorKind (incl. Unicode)
		if optional {
			return r.ReadNullableByteVector()
		}
		b, e := r.ReadByteVector()
		return b, false, e
	}
}

// DecodeBytes decodes a string or byte-vector field under none/constant/
// default/copy. Delta and tail have dedicated functions (DecodeASCIIDelta,
// DecodeUnicodeDelta, DecodeASCIITail) because their wire/combine logic differs.
func DecodeBytes(r *Reader, pm *PMAP, op Operator, kind BytesKind, optional, hasInitial bool, initial []byte, slot *BytesSlot) (val []byte, present bool, err error) {
	var pmBit bool
	if op == OpDefault || op == OpCopy || (op == OpConstant && optional) {
		pmBit = pm.Next()
	}
	return DecodeBytesBit(r, pmBit, op, kind, optional, hasInitial, initial, slot)
}

// DecodeBytesBit is DecodeBytes with an already-extracted presence-map bit.
func DecodeBytesBit(r *Reader, pmBit bool, op Operator, kind BytesKind, optional, hasInitial bool, initial []byte, slot *BytesSlot) (val []byte, present bool, err error) {
	switch op {
	case OpNone:
		v, null, err := r.readBytesValue(kind, optional)
		if err != nil || (optional && null) {
			return nil, false, err
		}
		return v, true, nil

	case OpConstant:
		if !optional || pmBit {
			return initial, true, nil
		}
		return nil, false, nil

	case OpDefault:
		if pmBit {
			v, null, err := r.readBytesValue(kind, optional)
			if err != nil || (optional && null) {
				return nil, false, err
			}
			return v, true, nil
		}
		if hasInitial {
			return initial, true, nil
		}
		if optional {
			return nil, false, nil
		}
		return nil, false, ErrD5

	case OpCopy:
		if pmBit {
			v, null, err := r.readBytesValue(kind, optional)
			if err != nil {
				return nil, false, err
			}
			if optional && null {
				slot.State = Empty
				return nil, false, nil
			}
			slot.set(v)
			return v, true, nil
		}
		switch slot.State {
		case Assigned:
			return slot.Val, true, nil
		case Undefined:
			if hasInitial {
				slot.set(initial)
				return slot.Val, true, nil
			}
			if optional {
				slot.State = Empty
				return nil, false, nil
			}
			return nil, false, ErrD5
		default:
			if optional {
				return nil, false, nil
			}
			return nil, false, ErrD6
		}
	}
	return nil, false, errUnsupportedOperator(op)
}

// stringBase resolves the base value for delta: assigned -> previous;
// undefined -> initial or the empty default; empty -> ERR D6.
func stringBase(slot *BytesSlot, hasInitial bool, initial []byte) ([]byte, error) {
	switch slot.State {
	case Assigned:
		return slot.Val, nil
	case Empty:
		return nil, ErrD6
	default:
		if hasInitial {
			return initial, nil
		}
		return nil, nil
	}
}

// applyStringDelta combines a subtraction length and an appended part with a
// base (§6.3.7.3): a non-negative subtraction removes from the back and appends
// to the back; a negative subtraction (excess-1 encoded) removes from the front
// and prepends to the front.
func applyStringDelta(base []byte, subLen int64, part []byte) ([]byte, error) {
	if subLen >= 0 {
		if subLen > int64(len(base)) {
			return nil, ErrD7
		}
		kept := base[:int64(len(base))-subLen]
		out := make([]byte, 0, len(kept)+len(part))
		out = append(out, kept...)
		out = append(out, part...)
		return out, nil
	}
	remove := -subLen - 1 // excess-1: -1 encodes "prepend, remove nothing"
	if remove > int64(len(base)) {
		return nil, ErrD7
	}
	kept := base[remove:]
	out := make([]byte, 0, len(part)+len(kept))
	out = append(out, part...)
	out = append(out, kept...)
	return out, nil
}

// DecodeASCIIDelta decodes an ASCII string field under the delta operator.
func DecodeASCIIDelta(r *Reader, optional, hasInitial bool, initial []byte, slot *BytesSlot) (val []byte, present bool, err error) {
	subLen, null, err := r.readDelta(optional)
	if err != nil || null {
		return nil, false, err // optional NULL: previous value untouched
	}
	part, _, err := r.readASCIIBytes(false)
	if err != nil {
		return nil, false, err
	}
	base, err := stringBase(slot, hasInitial, initial)
	if err != nil {
		return nil, false, err
	}
	val, err = applyStringDelta(base, subLen, part)
	if err != nil {
		return nil, false, err
	}
	slot.set(val)
	return val, true, nil
}

// DecodeUnicodeDelta decodes a Unicode string field under the delta operator.
// The appended part is a byte vector of UTF-8 bytes rather than an ASCII entity.
func DecodeUnicodeDelta(r *Reader, optional, hasInitial bool, initial []byte, slot *BytesSlot) (val []byte, present bool, err error) {
	subLen, null, err := r.readDelta(optional)
	if err != nil || null {
		return nil, false, err
	}
	part, err := r.ReadByteVector()
	if err != nil {
		return nil, false, err
	}
	base, err := stringBase(slot, hasInitial, initial)
	if err != nil {
		return nil, false, err
	}
	val, err = applyStringDelta(base, subLen, part)
	if err != nil {
		return nil, false, err
	}
	slot.set(val)
	return val, true, nil
}

// tailBase resolves the base value for the tail operator: assigned -> previous;
// undefined/empty -> initial or the empty default (§6.3.8).
func tailBase(slot *BytesSlot, hasInitial bool, initial []byte) []byte {
	if slot.State == Assigned {
		return slot.Val
	}
	if hasInitial {
		return initial
	}
	return nil
}

// applyTail combines a tail value with a base (§6.3.8.1): remove len(tail)
// bytes from the back of base and append tail; if the tail is longer than the
// base, the result is the tail.
func applyTail(base, tail []byte) []byte {
	if len(tail) >= len(base) {
		return append([]byte(nil), tail...)
	}
	kept := base[:len(base)-len(tail)]
	out := make([]byte, 0, len(base))
	out = append(out, kept...)
	out = append(out, tail...)
	return out
}

// DecodeASCIITail decodes an ASCII string field under the tail operator.
func DecodeASCIITail(r *Reader, pm *PMAP, optional, hasInitial bool, initial []byte, slot *BytesSlot) (val []byte, present bool, err error) {
	return DecodeASCIITailBit(r, pm.Next(), optional, hasInitial, initial, slot)
}

// DecodeASCIITailBit is DecodeASCIITail with an already-extracted presence-map bit.
func DecodeASCIITailBit(r *Reader, pmBit, optional, hasInitial bool, initial []byte, slot *BytesSlot) (val []byte, present bool, err error) {
	if pmBit { // tail value present in stream
		part, null, err := r.readASCIIBytes(optional)
		if err != nil {
			return nil, false, err
		}
		if null {
			slot.State = Empty
			return nil, false, nil
		}
		val = applyTail(tailBase(slot, hasInitial, initial), part)
		slot.set(val)
		return val, true, nil
	}
	// Tail value not present: resolve from the previous-value state.
	switch slot.State {
	case Assigned:
		return slot.Val, true, nil
	case Undefined:
		if hasInitial {
			slot.set(initial)
			return slot.Val, true, nil
		}
		if optional {
			slot.State = Empty
			return nil, false, nil
		}
		return nil, false, ErrD6
	default: // Empty
		if optional {
			return nil, false, nil
		}
		return nil, false, ErrD7
	}
}
