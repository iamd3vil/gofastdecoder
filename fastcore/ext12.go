package fastcore

import "time"

// FAST 1.2 extension primitives.
//
// enum and set fields are encoded as ordinary SBIT-encoded (unsigned) integers,
// so they are decoded with DecodeUint and mapped to elements/flags by generated
// code. boolean is an unsigned integer constrained to 0/1 (nullable: 0=NULL,
// 1=false, 2=true — exactly the nullable-uint shift, so ReadNullableUint yields
// 0/1). timestamp is a signed integer count of time units since an epoch and is
// decoded with DecodeInt; the helpers below convert the count to a time.Time.
//
// bitGroup packs two or more small fixed-width fields into one SBIT-encoded
// entity, assigned most-significant-bit first across the 7 data bits of each
// byte, possibly spanning byte boundaries (the 'SAABCxxx' layout).

// Bool converts a decoded boolean field value (0/1) to a Go bool.
func Bool(v uint64) bool { return v != 0 }

// TryReadBitGroup64 reads a single-byte bit group inline, returning its 7 data
// bits left-aligned in bits. When ok is false, fall back to ReadBitGroup64.
func (r *Reader) TryReadBitGroup64() (bits uint64, numBits int, ok bool) {
	if r.pos < len(r.buf) {
		if b := r.buf[r.pos]; b >= 0x80 {
			r.pos++
			return uint64(b&0x7f) << 57, 7, true
		}
	}
	return 0, 0, false
}

// ReadBitGroup64Slow decodes a multi-byte (or empty-buffer) <=63-bit bit group.
// Generated decoders call it after TryReadBitGroup64 returns ok=false.
func (r *Reader) ReadBitGroup64Slow() (uint64, int, error) { return r.readBitGroup64Slow() }

// ReadBitGroup64 reads one SBIT entity whose payload fits in 63 bits and
// returns its data bits left-aligned in bits along with the available bit count.
// If the wire entity spans more than 9 bytes, remaining bytes are consumed and
// numBits reflects the total wire bit count (capped at 63 readable bits in bits).
func (r *Reader) ReadBitGroup64() (bits uint64, numBits int, err error) {
	if r.pos < len(r.buf) {
		if b := r.buf[r.pos]; b&0x80 != 0 {
			r.pos++
			return uint64(b&0x7f) << 57, 7, nil
		}
	}
	return r.readBitGroup64Slow()
}

func (r *Reader) readBitGroup64Slow() (uint64, int, error) {
	buf, pos := r.buf, r.pos
	var bits uint64
	n := 0
	for pos < len(buf) {
		b := buf[pos]
		pos++
		if n < 63 {
			bits |= uint64(b&0x7f) << (57 - n)
		}
		n += 7
		if b&0x80 != 0 {
			r.pos = pos
			return bits, n, nil
		}
	}
	r.pos = pos
	return 0, 0, ErrEndOfStream
}

// BitReader reads fixed-width bit fields from a single SBIT-encoded entity,
// most-significant-bit first, as used by a FAST 1.2 bit group.
type BitReader struct {
	bits    uint64 // up to 63 unread bits, MSB first
	avail   int    // unread bits currently in bits
	data    []byte // overflow 7-bit groups beyond the first 9
	dataPos int
	numBits int
	cursor  int
}

// ReadBitGroup reads one SBIT entity from the stream into dst (reused to avoid
// allocation) and returns a BitReader over its packed data bits.
func (r *Reader) ReadBitGroup(dst []byte) (BitReader, error) {
	if r.pos < len(r.buf) {
		if b := r.buf[r.pos]; b&0x80 != 0 {
			r.pos++
			return BitReader{bits: uint64(b&0x7f) << 57, avail: 7, data: dst[:0], numBits: 7}, nil
		}
	}
	return r.readBitGroupSlow(dst)
}

func (r *Reader) readBitGroupSlow(dst []byte) (BitReader, error) {
	buf, pos := r.buf, r.pos
	var bits uint64
	avail := 0
	total := 0
	dst = dst[:0]
	for {
		if pos >= len(buf) {
			r.pos = pos
			return BitReader{}, ErrEndOfStream
		}
		b := buf[pos]
		pos++
		if avail < 63 {
			bits |= uint64(b&0x7f) << (57 - avail)
			avail += 7
		} else {
			dst = append(dst, b&0x7f)
		}
		total += 7
		if b&0x80 != 0 {
			break
		}
	}
	r.pos = pos
	return BitReader{bits: bits, avail: avail, data: dst, numBits: total}, nil
}

// ReadBits reads the next n bits (1..64) as an unsigned value, MSB first.
func (b *BitReader) ReadBits(n int) (uint64, error) {
	if n == 0 {
		return 0, nil
	}
	if n > 0 && n <= b.avail {
		v := b.bits >> uint(64-n)
		b.bits <<= uint(n)
		b.avail -= n
		b.cursor += n
		return v, nil
	}
	return b.readBitsSlow(n)
}

func (b *BitReader) readBitsSlow(n int) (uint64, error) {
	if n < 0 || n > 64 {
		return 0, ErrOverflow
	}
	if b.cursor+n > b.numBits {
		return 0, ErrEndOfStream
	}
	var v uint64
	rem := n
	if b.avail > 0 {
		take := min(rem, b.avail)
		v = b.bits >> uint(64-take)
		b.bits <<= uint(take)
		b.avail -= take
		b.cursor += take
		rem -= take
	}
	for rem > 0 {
		if b.avail == 0 {
			for b.avail <= 56 && b.dataPos < len(b.data) {
				b.bits |= uint64(b.data[b.dataPos]) << uint(57-b.avail)
				b.dataPos++
				b.avail += 7
			}
		}
		take := min(rem, b.avail)
		v = (v << uint(take)) | (b.bits >> uint(64-take))
		b.bits <<= uint(take)
		b.avail -= take
		b.cursor += take
		rem -= take
	}
	return v, nil
}

// ReadBitsSigned reads n bits as a two's-complement signed value (FAST 1.2
// int2..int7 within a bit group).
func (b *BitReader) ReadBitsSigned(n int) (int64, error) {
	u, err := b.ReadBits(n)
	if err != nil {
		return 0, err
	}
	if n > 0 && u&(1<<(uint(n)-1)) != 0 {
		return int64(u) - (1 << uint(n)), nil // sign-extend
	}
	return int64(u), nil
}

// BitsConsumed reports how many bits have been read.
func (b *BitReader) BitsConsumed() int { return b.cursor }

// Buffer returns the backing byte slice, so a caller that passed a reusable
// buffer to ReadBitGroup can store the (possibly grown) slice for reuse.
func (b *BitReader) Buffer() []byte { return b.data }

// TimeUnit is the granularity of a FAST 1.2 timestamp (§Timestamp Data Type).
type TimeUnit uint8

const (
	UnitDay TimeUnit = iota
	UnitSecond
	UnitMillisecond
	UnitMicrosecond
	UnitNanosecond
)

// TimestampUTC converts a unit count since the UNIX epoch to a UTC time.Time.
// (The "today" epoch / UTCTimeOnly case is a time-of-day offset and is handled
// by generated code using Duration.)
func TimestampUTC(count int64, u TimeUnit) time.Time {
	switch u {
	case UnitDay:
		return time.Unix(count*86400, 0).UTC()
	case UnitSecond:
		return time.Unix(count, 0).UTC()
	case UnitMillisecond:
		return time.Unix(0, count*int64(time.Millisecond)).UTC()
	case UnitMicrosecond:
		return time.Unix(0, count*int64(time.Microsecond)).UTC()
	default: // UnitNanosecond
		return time.Unix(0, count).UTC()
	}
}

// Duration returns the time.Duration represented by count units of u. For
// UnitDay this is count*24h.
func (u TimeUnit) Duration(count int64) time.Duration {
	switch u {
	case UnitDay:
		return time.Duration(count) * 24 * time.Hour
	case UnitSecond:
		return time.Duration(count) * time.Second
	case UnitMillisecond:
		return time.Duration(count) * time.Millisecond
	case UnitMicrosecond:
		return time.Duration(count) * time.Microsecond
	default:
		return time.Duration(count)
	}
}
