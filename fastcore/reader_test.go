package fastcore

import "testing"

func TestReadEntityUnsigned(t *testing.T) {
	cases := []struct {
		in   []byte
		want uint64
	}{
		{[]byte{0x80}, 0},          // single zero group
		{[]byte{0x81}, 1},          // 1
		{[]byte{0x82}, 2},          // 2
		{[]byte{0x39, 0xC5}, 7365}, // (57<<7)|69
		{[]byte{0x10, 0x00, 0x00, 0x00, 0x80}, 4294967296}, // 2^32, spec §10.6.1 note
	}
	for _, c := range cases {
		r := NewReader(c.in)
		got, err := r.ReadUint()
		if err != nil {
			t.Fatalf("ReadUint(% x): %v", c.in, err)
		}
		if got != c.want {
			t.Errorf("ReadUint(% x) = %d, want %d", c.in, got, c.want)
		}
		if r.Remaining() != 0 {
			t.Errorf("ReadUint(% x): %d bytes left", c.in, r.Remaining())
		}
	}
}

func TestReadEntitySigned(t *testing.T) {
	cases := []struct {
		in   []byte
		want int64
	}{
		{[]byte{0x82}, 2},          // +2
		{[]byte{0xFE}, -2},         // 1111110 -> sign-extended = -2
		{[]byte{0xFF}, -1},         // -1
		{[]byte{0xC0}, -64},        // 1000000 -> -64
		{[]byte{0x00, 0xC0}, 64},   // spec §10.6.1.1 note: 64 needs leading zero group
		{[]byte{0x3F, 0xFF}, 8191}, // (63<<7)|127
	}
	for _, c := range cases {
		r := NewReader(c.in)
		got, err := r.ReadInt()
		if err != nil {
			t.Fatalf("ReadInt(% x): %v", c.in, err)
		}
		if got != c.want {
			t.Errorf("ReadInt(% x) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestNullableInt(t *testing.T) {
	// NULL is the all-zero entity (0x80).
	r := NewReader([]byte{0x80})
	if _, null, err := r.ReadNullableUint(); err != nil || !null {
		t.Errorf("nullable uint NULL: null=%v err=%v", null, err)
	}
	// 0x81 -> transmitted 1 -> value 0 (shift undone).
	r = NewReader([]byte{0x81})
	if v, null, err := r.ReadNullableUint(); err != nil || null || v != 0 {
		t.Errorf("nullable uint 0: v=%d null=%v err=%v", v, null, err)
	}
	// signed negative is not shifted: 0xFE -> -2.
	r = NewReader([]byte{0xFE})
	if v, null, err := r.ReadNullableInt(); err != nil || null || v != -2 {
		t.Errorf("nullable int -2: v=%d null=%v err=%v", v, null, err)
	}
}

func TestPMAP(t *testing.T) {
	// 0xC0 = stop bit set, data 1000000 -> first bit 1, rest 0.
	r := NewReader([]byte{0xC0})
	pm, err := r.ReadPMAP(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !pm.Next() {
		t.Error("bit 0 should be set")
	}
	for i := 1; i < 10; i++ {
		if pm.Next() {
			t.Errorf("bit %d should be clear (incl. infinite zero suffix)", i)
		}
	}
	if pm.BitsConsumed() != 10 {
		t.Errorf("BitsConsumed = %d, want 10", pm.BitsConsumed())
	}
}

func TestReadASCII(t *testing.T) {
	// "value": 0x76 0x61 0x6C 0x75 0xE5 (last byte has stop bit).
	r := NewReader([]byte{0x76, 0x61, 0x6C, 0x75, 0xE5})
	if s, err := r.ReadASCII(); err != nil || s != "value" {
		t.Errorf("ReadASCII = %q err=%v, want \"value\"", s, err)
	}
	// empty string: single 0x80.
	r = NewReader([]byte{0x80})
	if s, err := r.ReadASCII(); err != nil || s != "" {
		t.Errorf("ReadASCII empty = %q err=%v", s, err)
	}
	// nullable NULL: single 0x80.
	r = NewReader([]byte{0x80})
	if s, null, err := r.ReadNullableASCII(); err != nil || !null || s != "" {
		t.Errorf("ReadNullableASCII NULL: s=%q null=%v err=%v", s, null, err)
	}
}

func TestReadByteVector(t *testing.T) {
	// length 5 (0x85) then raw "value".
	r := NewReader([]byte{0x85, 0x76, 0x61, 0x6C, 0x75, 0x65})
	b, err := r.ReadByteVector()
	if err != nil || string(b) != "value" {
		t.Errorf("ReadByteVector = %q err=%v", b, err)
	}
}

// Regression tests for bugs found in review.

func TestSignedOverflowGuard(t *testing.T) {
	// More than 10 continuation groups cannot fit int64 -> ErrOverflow,
	// rather than silently wrapping (review bug 1).
	in := []byte{0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x81}
	r := NewReader(in)
	if _, err := r.ReadInt(); err != ErrOverflow {
		t.Errorf("ReadInt(11 groups) err = %v, want ErrOverflow", err)
	}
}

func TestIncrementWidthWrap(t *testing.T) {
	// uInt32 at its max increments (no pmap bit) to 0, not 2^32 (review bug 2).
	r := NewReader([]byte{0x80}) // pmap: increment bit clear
	pm, _ := r.ReadPMAP(nil)
	slot := UintSlot{State: Assigned, Val: 0xFFFFFFFF}
	v, present, err := DecodeUint(r, &pm, OpIncrement, W32, false, true, 0, &slot)
	if err != nil || !present || v != 0 {
		t.Errorf("uInt32 increment wrap = %d present=%v err=%v, want 0", v, present, err)
	}
	// int32 max wraps to int32 min.
	r = NewReader([]byte{0x80})
	pm, _ = r.ReadPMAP(nil)
	islot := IntSlot{State: Assigned, Val: 0x7FFFFFFF}
	iv, _, err := DecodeInt(r, &pm, OpIncrement, W32, false, true, 0, &islot)
	if err != nil || iv != -0x80000000 {
		t.Errorf("int32 increment wrap = %d err=%v, want -2147483648", iv, err)
	}
}

func TestOverlongNullableASCII(t *testing.T) {
	// Nullable entity 0x00 0x41 is an overlong "A" (review bug 3): the nullable
	// preamble was unnecessary for a non-NUL-leading string.
	r := NewReader([]byte{0x00, 0xC1}) // data bytes 0x00, 0x41
	if _, _, err := r.ReadNullableASCII(); err != ErrOverlong {
		t.Errorf("ReadNullableASCII overlong err = %v, want ErrOverlong", err)
	}
}

func TestTryReadPrimitives(t *testing.T) {
	r := NewReader([]byte{0x85, 0xFE, 0x80, 0x81, 0x80, 0x81, 0xFE})
	if v, ok := r.TryReadUint(); !ok || v != 5 {
		t.Fatalf("TryReadUint = (%d,%v), want (5,true)", v, ok)
	}
	if v, ok := r.TryReadInt(); !ok || v != -2 {
		t.Fatalf("TryReadInt = (%d,%v), want (-2,true)", v, ok)
	}
	if v, null, ok := r.TryReadNullableUint(); !ok || !null || v != 0 {
		t.Fatalf("TryReadNullableUint null = (%d,%v,%v), want (0,true,true)", v, null, ok)
	}
	if v, null, ok := r.TryReadNullableUint(); !ok || null || v != 0 {
		t.Fatalf("TryReadNullableUint 0 = (%d,%v,%v), want (0,false,true)", v, null, ok)
	}
	if v, null, ok := r.TryReadNullableInt(); !ok || !null || v != 0 {
		t.Fatalf("TryReadNullableInt null = (%d,%v,%v), want (0,true,true)", v, null, ok)
	}
	if v, null, ok := r.TryReadNullableInt(); !ok || null || v != 0 {
		t.Fatalf("TryReadNullableInt 0 = (%d,%v,%v), want (0,false,true)", v, null, ok)
	}
	if v, null, ok := r.TryReadNullableInt(); !ok || null || v != -2 {
		t.Fatalf("TryReadNullableInt -2 = (%d,%v,%v), want (-2,false,true)", v, null, ok)
	}
	if r.Remaining() != 0 {
		t.Fatalf("remaining = %d, want 0", r.Remaining())
	}

	// Multi-byte entity declines TryRead without advancing pos.
	r.Reset([]byte{0x01, 0x82})
	if _, ok := r.TryReadUint(); ok || r.Pos() != 0 {
		t.Fatalf("TryReadUint multi-byte advanced: ok=%v pos=%d", ok, r.Pos())
	}
	if v, err := r.ReadUint(); err != nil || v != 130 {
		t.Fatalf("ReadUint fallback = (%d,%v), want (130,nil)", v, err)
	}

	// Single-byte ASCII & ByteVector TryRead helpers.
	r.Reset([]byte{0xC2, 0x80, 0x80, 0xC1, 0x83, 'x', 'y', 'z'})
	if s, ok := r.TryReadASCII(); !ok || s != "B" {
		t.Fatalf("TryReadASCII B = (%q,%v)", s, ok)
	}
	if s, ok := r.TryReadASCII(); !ok || s != "" {
		t.Fatalf("TryReadASCII empty = (%q,%v)", s, ok)
	}
	if s, null, ok := r.TryReadNullableASCII(); !ok || !null || s != "" {
		t.Fatalf("TryReadNullableASCII null = (%q,%v,%v)", s, null, ok)
	}
	if s, null, ok := r.TryReadNullableASCII(); !ok || null || s != "A" {
		t.Fatalf("TryReadNullableASCII A = (%q,%v,%v)", s, null, ok)
	}
	if b, ok := r.TryReadByteVector(); !ok || string(b) != "xyz" {
		t.Fatalf("TryReadByteVector = (%q,%v)", b, ok)
	}
	if r.Remaining() != 0 {
		t.Fatalf("remaining = %d, want 0", r.Remaining())
	}

	// Zero-alloc ASCII-into-slice helpers (single-byte, multi-byte, empty, NULL, overlong).
	r.Reset([]byte{0xC2, 0x41, 0x41, 0x50, 0xCC, 0x80, 0x80, 0xC1, 0x00, 0xC1})
	dst := make([]byte, 0, 8)
	if b, ok := r.TryReadASCIIInto(dst); !ok || string(b) != "B" {
		t.Fatalf("TryReadASCIIInto B = (%q,%v)", b, ok)
	}
	if b, ok := r.TryReadASCIIInto(dst); ok || b != nil {
		t.Fatalf("TryReadASCIIInto multi-byte should decline: (%q,%v)", b, ok)
	}
	b, err := r.ReadASCIIInto(dst)
	if err != nil || string(b) != "AAPL" {
		t.Fatalf("ReadASCIIInto AAPL = (%q,%v)", b, err)
	}
	if b, ok := r.TryReadASCIIInto(dst); !ok || len(b) != 0 {
		t.Fatalf("TryReadASCIIInto empty = (%q,%v)", b, ok)
	}
	if b, null, ok := r.TryReadNullableASCIIInto(dst); !ok || !null || len(b) != 0 {
		t.Fatalf("TryReadNullableASCIIInto null = (%q,%v,%v)", b, null, ok)
	}
	if b, null, ok := r.TryReadNullableASCIIInto(dst); !ok || null || string(b) != "A" {
		t.Fatalf("TryReadNullableASCIIInto A = (%q,%v,%v)", b, null, ok)
	}
	if _, _, err := r.ReadNullableASCIIInto(dst); err != ErrOverlong {
		t.Fatalf("ReadNullableASCIIInto overlong err = %v, want ErrOverlong", err)
	}
}

func TestReadPMAP64AndSkipPMAP(t *testing.T) {
	// 1-byte, 2-byte, 3-byte, and 10-byte PMAPs match PMAP.Next for bits 0..62.
	cases := [][]byte{
		{0xF0},
		{0x55, 0xAA},
		{0x40, 0x01, 0x81},
		{0x40, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0xC0},
	}
	for _, in := range cases {
		r1 := NewReader(in)
		pm, err := r1.ReadPMAP(nil)
		if err != nil {
			t.Fatalf("ReadPMAP(%x): %v", in, err)
		}
		r2 := NewReader(in)
		bits, err := r2.ReadPMAP64()
		if err != nil {
			t.Fatalf("ReadPMAP64(%x): %v", in, err)
		}
		if r2.Pos() != len(in) {
			t.Fatalf("ReadPMAP64(%x) pos=%d, want %d", in, r2.Pos(), len(in))
		}
		for i := range 63 {
			got := (bits>>(63-i))&1 == 1
			want := pm.Next()
			if got != want {
				t.Fatalf("ReadPMAP64(%x) bit %d = %v, want %v", in, i, got, want)
			}
		}
		r3 := NewReader(in)
		if err := r3.SkipPMAP(); err != nil || r3.Pos() != len(in) {
			t.Fatalf("SkipPMAP(%x) pos=%d err=%v", in, r3.Pos(), err)
		}
	}
	if _, err := NewReader([]byte{0x01}).ReadPMAP64(); err != ErrEndOfStream {
		t.Fatalf("truncated ReadPMAP64 err = %v, want ErrEndOfStream", err)
	}
	if err := NewReader([]byte{0x01}).SkipPMAP(); err != ErrEndOfStream {
		t.Fatalf("truncated SkipPMAP err = %v, want ErrEndOfStream", err)
	}
}
