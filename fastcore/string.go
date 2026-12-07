package fastcore

// ASCII strings are stop-bit entities whose data bytes are 7-bit characters
// (§10.6.3). A leading zero-preamble (a data byte of 0x00) distinguishes the
// empty string from NULL and guards against overlong encodings. Byte vectors
// (§10.6.5) and Unicode strings (§10.6.4, a UTF-8 byte vector) use a length
// preamble followed by raw 8-bit bytes.

// ErrOverlong is reported for an encoding that carries a redundant zero-preamble
// (a reportable error, §10.6.3 [ERR R9]).
var ErrOverlong = stringError("fastcore: overlong string encoding")

type stringError string

func (e stringError) Error() string { return string(e) }

// asciiTable backs single-byte ASCII strings so TryReadASCII/ReadASCII return
// 1-byte strings without touching r.scratch or calling runtime.slicebytetostring.
const asciiTable = "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f" +
	"\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f" +
	" !\"#$%&'()*+,-./0123456789:;<=>?" +
	"@ABCDEFGHIJKLMNOPQRSTUVWXYZ[\\]^_" +
	"`abcdefghijklmnopqrstuvwxyz{|}~\x7f"

// TryReadASCII decodes a single-byte mandatory ASCII entity inline without
// allocation. When ok is false, the caller falls back to ReadASCII.
func (r *Reader) TryReadASCII() (string, bool) {
	if r.pos < len(r.buf) {
		if b := r.buf[r.pos]; b >= 0x80 {
			r.pos++
			if b == 0x80 {
				return "", true
			}
			c := b & 0x7f
			return asciiTable[c : c+1], true
		}
	}
	return "", false
}

// TryReadNullableASCII decodes a single-byte optional ASCII entity inline
// without allocation. When ok is false, the caller falls back to ReadNullableASCII.
func (r *Reader) TryReadNullableASCII() (s string, null, ok bool) {
	if r.pos < len(r.buf) {
		if b := r.buf[r.pos]; b >= 0x80 {
			r.pos++
			if b == 0x80 {
				return "", true, true
			}
			c := b & 0x7f
			return asciiTable[c : c+1], false, true
		}
	}
	return "", false, false
}

// TryReadASCIIInto decodes a single-byte mandatory ASCII entity into dst,
// reusing dst's backing capacity without allocation. When ok is false, the
// caller falls back to ReadASCIIInto.
func (r *Reader) TryReadASCIIInto(dst []byte) ([]byte, bool) {
	if r.pos < len(r.buf) {
		if b := r.buf[r.pos]; b >= 0x80 {
			if b == 0x80 {
				r.pos++
				return dst[:0], true
			}
			if cap(dst) >= 1 {
				r.pos++
				out := dst[:1]
				out[0] = b & 0x7f
				return out, true
			}
		}
	}
	return nil, false
}

// TryReadNullableASCIIInto decodes a single-byte optional ASCII entity into
// dst without allocation. On NULL it returns (dst[:0], true, true). When ok is
// false, the caller falls back to ReadNullableASCIIInto.
func (r *Reader) TryReadNullableASCIIInto(dst []byte) (out []byte, null, ok bool) {
	if r.pos < len(r.buf) {
		if b := r.buf[r.pos]; b >= 0x80 {
			if b == 0x80 {
				r.pos++
				return dst[:0], true, true
			}
			if cap(dst) >= 1 {
				r.pos++
				out = dst[:1]
				out[0] = b & 0x7f
				return out, false, true
			}
		}
	}
	return nil, false, false
}

// readASCIIInto reads one ASCII entity directly into dst (growing only when
// cap(dst) is too small), stripping the stop bit and any zero-preamble.
func (r *Reader) readASCIIInto(dst []byte, nullable bool) (b []byte, null bool, err error) {
	buf, pos := r.buf, r.pos
	start := pos
	for {
		if pos >= len(buf) {
			r.pos = pos
			return nil, false, ErrEndOfStream
		}
		if buf[pos]&0x80 != 0 {
			pos++
			break
		}
		pos++
	}
	r.pos = pos
	n := pos - start
	if cap(dst) < n {
		dst = make([]byte, n)
	}
	data := dst[:n]
	copy(data, buf[start:pos])
	data[n-1] &= 0x7f
	if data[0] != 0 {
		return data, false, nil
	}
	res, isNull, err := interpretASCII(data, nullable)
	if err != nil || isNull {
		return nil, isNull, err
	}
	if len(res) > 0 && &res[0] != &dst[0] {
		copy(dst, res)
	}
	return dst[:len(res)], false, nil
}

// ReadASCIIInto reads a mandatory ASCII string into dst, reusing dst's capacity
// to avoid allocation once warm.
func (r *Reader) ReadASCIIInto(dst []byte) ([]byte, error) {
	b, _, err := r.readASCIIInto(dst, false)
	return b, err
}

// ReadNullableASCIIInto reads an optional ASCII string into dst, reusing dst's
// capacity to avoid allocation once warm.
func (r *Reader) ReadNullableASCIIInto(dst []byte) (b []byte, null bool, err error) {
	return r.readASCIIInto(dst, true)
}

// readASCIIBytes reads one ASCII entity and returns its decoded value bytes.
// The result is backed by r.scratch and only valid until the next ASCII read
// on r; callers that retain it must copy.
func (r *Reader) readASCIIBytes(nullable bool) (b []byte, null bool, err error) {
	buf, pos := r.buf, r.pos
	start := pos
	for {
		if pos >= len(buf) {
			r.pos = pos
			return nil, false, ErrEndOfStream
		}
		if buf[pos]&0x80 != 0 {
			pos++
			break
		}
		pos++
	}
	r.pos = pos
	// Only the final byte carries the stop bit, so copy and mask just that one.
	n := pos - start
	if cap(r.scratch) < n {
		r.scratch = make([]byte, n)
	}
	data := r.scratch[:n]
	copy(data, buf[start:pos])
	data[n-1] &= 0x7f
	if data[0] != 0 {
		return data, false, nil
	}
	return interpretASCII(data, nullable)
}

// ReadASCII reads a mandatory ASCII string.
func (r *Reader) ReadASCII() (string, error) {
	if s, ok := r.TryReadASCII(); ok {
		return s, nil
	}
	b, _, err := r.readASCIIBytes(false)
	if err != nil {
		return "", err
	}
	if len(b) == 1 {
		c := b[0]
		if c < 128 {
			return asciiTable[c : c+1], nil
		}
	}
	return string(b), nil
}

// ReadNullableASCII reads an optional ASCII string. A single all-zero entity
// (byte 0x80) is NULL.
func (r *Reader) ReadNullableASCII() (s string, null bool, err error) {
	if s, null, ok := r.TryReadNullableASCII(); ok {
		return s, null, nil
	}
	b, null, err := r.readASCIIBytes(true)
	if err != nil || null {
		return "", null, err
	}
	if len(b) == 1 {
		c := b[0]
		if c < 128 {
			return asciiTable[c : c+1], false, nil
		}
	}
	return string(b), false, nil
}

// interpretASCII strips the zero-preamble from entity data bytes (§10.6.3),
// returning the value bytes. When nullable, a lone zero byte means NULL.
func interpretASCII(data []byte, nullable bool) (b []byte, null bool, err error) {
	if nullable {
		if len(data) == 1 && data[0] == 0 {
			return nil, true, nil // NULL
		}
		if data[0] == 0 {
			// A nullable zero-preamble is only legal when the value it guards
			// needs it: an empty string or a NUL-leading string. If the rest
			// starts with a non-zero byte, the preamble was unnecessary and the
			// encoding is overlong (§10.6.3 [ERR R9]).
			rest := data[1:]
			if rest[0] != 0 {
				return nil, false, ErrOverlong
			}
			data = rest
		}
		// else: no preamble — a plain non-nullable string follows.
	}
	if len(data) == 1 && data[0] == 0 {
		return data[:0], false, nil // empty string
	}
	if len(data) >= 2 && data[0] == 0 {
		// Zero-preamble followed by content: leading "\0" chars are real, but a
		// non-zero byte right after the preamble makes the encoding overlong.
		if data[1] != 0 {
			return nil, false, ErrOverlong
		}
		data = data[1:]
	}
	return data, false, nil
}

// TryReadByteVector decodes a mandatory byte vector with a single-byte length
// preamble (0..127 bytes) inline without allocation.
func (r *Reader) TryReadByteVector() ([]byte, bool) {
	if r.pos < len(r.buf) {
		if b := r.buf[r.pos]; b >= 0x80 {
			end := r.pos + 1 + int(b&0x7f)
			if end <= len(r.buf) {
				start := r.pos + 1
				r.pos = end
				return r.buf[start:end], true
			}
		}
	}
	return nil, false
}

// ReadByteVector reads a mandatory byte vector: an unsigned length preamble
// followed by that many raw bytes (§10.6.5). The returned slice aliases the
// input buffer (zero-copy).
func (r *Reader) ReadByteVector() ([]byte, error) {
	n, err := r.ReadUint()
	if err != nil {
		return nil, err
	}
	return r.takeRaw(int(n))
}

// ReadNullableByteVector reads an optional byte vector; a NULL length preamble
// means NULL.
func (r *Reader) ReadNullableByteVector() (b []byte, null bool, err error) {
	n, isNull, err := r.ReadNullableUint()
	if err != nil {
		return nil, false, err
	}
	if isNull {
		return nil, true, nil
	}
	b, err = r.takeRaw(int(n))
	return b, false, err
}

func (r *Reader) takeRaw(n int) ([]byte, error) {
	if n < 0 || n > len(r.buf)-r.pos {
		return nil, ErrEndOfStream
	}
	b := r.buf[r.pos : r.pos+n]
	r.pos += n
	return b, nil
}
