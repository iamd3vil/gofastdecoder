package fastcore

// PMAP is a decoded presence map: a stop-bit entity whose 7-bit data groups
// form a sequence of bits consumed in field-entry order, most-significant bit
// first (§10.5). A presence map logically has an infinite suffix of zeroes, so
// reading past the transmitted bits yields false rather than an error.
//
// The first nine groups (63 bits — more than any realistic template needs) are
// packed into a single uint64 shift register so Next is a shift and a test;
// longer maps spill the remaining groups into ext and are loaded on demand.
type PMAP struct {
	bits   uint64 // unread bits, most significant first (next bit is bit 63)
	n      int    // number of unread bits currently in bits
	ext    []byte // 7-bit groups beyond the first nine, loaded as bits drains
	extPos int    // next ext group to load
	cursor int    // total bits consumed via Next
}

// ReadPMAP reads a presence-map entity from the stream. dst is retained as
// scratch for maps too long for the shift register (reused across messages to
// avoid allocation); retrieve it with Buffer.
func (r *Reader) ReadPMAP(dst []byte) (PMAP, error) {
	if r.pos < len(r.buf) {
		if b := r.buf[r.pos]; b&0x80 != 0 { // single-group map
			r.pos++
			return PMAP{bits: uint64(b&0x7f) << 57, n: 7, ext: dst[:0]}, nil
		}
	}
	return r.readPMAPSlow(dst)
}

func (r *Reader) readPMAPSlow(dst []byte) (PMAP, error) {
	buf, pos := r.buf, r.pos
	var bits uint64
	n := 0
	dst = dst[:0]
	for {
		if pos >= len(buf) {
			r.pos = pos
			return PMAP{}, ErrEndOfStream
		}
		b := buf[pos]
		pos++
		if n < 63 {
			bits |= uint64(b&0x7f) << (57 - n)
			n += 7
		} else {
			dst = append(dst, b&0x7f)
		}
		if b&0x80 != 0 {
			break
		}
	}
	r.pos = pos
	return PMAP{bits: bits, n: n, ext: dst}, nil
}

// TryReadPMAP64 reads a single-byte presence map inline, returning its 7 data
// bits left-aligned in a uint64. When ok is false, fall back to ReadPMAP64.
func (r *Reader) TryReadPMAP64() (uint64, bool) {
	if r.pos < len(r.buf) {
		if b := r.buf[r.pos]; b >= 0x80 {
			r.pos++
			return uint64(b&0x7f) << 57, true
		}
	}
	return 0, false
}

// ReadPMAP64Slow decodes a multi-byte (or empty-buffer) presence map into a
// uint64. Generated decoders call it after TryReadPMAP64 returns ok=false.
func (r *Reader) ReadPMAP64Slow() (uint64, error) { return r.readPMAP64Slow() }

// ReadPMAP64 reads a presence-map entity and returns its first 63 data bits
// left-aligned in a uint64 (bit 0 at bit 63; trailing absent bits are 0).
// Any bytes past the 9th group are still consumed from the stream.
func (r *Reader) ReadPMAP64() (uint64, error) {
	if r.pos < len(r.buf) {
		if b := r.buf[r.pos]; b&0x80 != 0 {
			r.pos++
			return uint64(b&0x7f) << 57, nil
		}
	}
	return r.readPMAP64Slow()
}

func (r *Reader) readPMAP64Slow() (uint64, error) {
	buf, pos := r.buf, r.pos
	if pos >= len(buf) {
		return 0, ErrEndOfStream
	}
	b0 := buf[pos]
	pos++
	bits := uint64(b0&0x7f) << 57
	if b0&0x80 != 0 {
		r.pos = pos
		return bits, nil
	}
	if pos >= len(buf) {
		r.pos = pos
		return 0, ErrEndOfStream
	}
	b1 := buf[pos]
	pos++
	bits |= uint64(b1&0x7f) << 50
	if b1&0x80 != 0 {
		r.pos = pos
		return bits, nil
	}
	if pos >= len(buf) {
		r.pos = pos
		return 0, ErrEndOfStream
	}
	b2 := buf[pos]
	pos++
	bits |= uint64(b2&0x7f) << 43
	if b2&0x80 != 0 {
		r.pos = pos
		return bits, nil
	}
	n := 21
	for pos < len(buf) {
		b := buf[pos]
		pos++
		if n < 63 {
			bits |= uint64(b&0x7f) << (57 - n)
			n += 7
		}
		if b&0x80 != 0 {
			r.pos = pos
			return bits, nil
		}
	}
	r.pos = pos
	return 0, ErrEndOfStream
}

// SkipPMAP consumes a presence-map entity whose bits are not read.
func (r *Reader) SkipPMAP() error {
	if r.pos < len(r.buf) && r.buf[r.pos]&0x80 != 0 {
		r.pos++
		return nil
	}
	return r.skipPMAPSlow()
}

func (r *Reader) skipPMAPSlow() error {
	buf, pos := r.buf, r.pos
	for pos < len(buf) {
		b := buf[pos]
		pos++
		if b&0x80 != 0 {
			r.pos = pos
			return nil
		}
	}
	r.pos = pos
	return ErrEndOfStream
}

// Next returns the next presence-map bit, advancing the cursor. Bits beyond the
// transmitted length read as false.
func (p *PMAP) Next() bool {
	p.cursor++
	if p.n == 0 {
		if p.extPos >= len(p.ext) {
			return false
		}
		p.bits = uint64(p.ext[p.extPos]) << 57
		p.extPos++
		p.n = 7
	}
	bit := p.bits >> 63
	p.bits <<= 1
	p.n--
	return bit == 1
}

// BitsConsumed reports how many bits have been read via Next.
func (p *PMAP) BitsConsumed() int { return p.cursor }

// Buffer returns the scratch slice passed to ReadPMAP (possibly grown), so the
// caller can store it for reuse.
func (p *PMAP) Buffer() []byte { return p.ext }
