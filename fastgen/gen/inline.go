package gen

import (
	"fmt"
	"strings"

	"github.com/iamd3vil/gofastdecoder/fastgen/ast"
)

// opUsesSlot reports whether an operator persists dictionary state across
// messages (§6.3). None, constant, and default are stateless.
func opUsesSlot(k ast.OpKind) bool {
	switch k {
	case ast.Copy, ast.Increment, ast.Delta, ast.Tail:
		return true
	default:
		return false
	}
}

// isOptionalDefaultNoInit reports whether an instruction is a stateless
// optional default field with no initial value. A contiguous run of k such
// fields in a uint64-PMAP segment consumes k PMAP bits and does nothing when
// all k bits are clear, so it can be skipped with a single shift check.
func isOptionalDefaultNoInit(in ast.Instruction) bool {
	f, ok := in.(*ast.Field)
	if !ok || f.Presence != ast.Optional || f.Type == ast.BitGroup {
		return false
	}
	if f.Exponent != nil || f.Mantissa != nil {
		return false
	}
	return f.Op.Kind == ast.Default && !f.Op.HasInitial
}

// timestampExpr returns a direct time.Unix expression for a FAST 1.2 timestamp
// unit so generated code avoids the runtime TimeUnit switch in TimestampUTC.
func timestampExpr(vExpr, unit string) string {
	switch unit {
	case "day":
		return fmt.Sprintf("time.Unix(%s*86400, 0).UTC()", vExpr)
	case "second":
		return fmt.Sprintf("time.Unix(%s, 0).UTC()", vExpr)
	case "microsecond":
		return fmt.Sprintf("time.Unix(0, %s*int64(time.Microsecond)).UTC()", vExpr)
	case "nanosecond":
		return fmt.Sprintf("time.Unix(0, %s).UTC()", vExpr)
	default:
		return fmt.Sprintf("time.Unix(0, %s*int64(time.Millisecond)).UTC()", vExpr)
	}
}

// emitTryReadUint writes code that reads an unsigned wire value into vVar.
func emitTryReadUint(b *strings.Builder, vVar string) {
	fmt.Fprintf(b, "%s, ok := r.TryReadUint()\nif !ok {\n\tvar err error\n\tif %s, err = r.ReadUintSlow(); err != nil {\n\t\treturn err\n\t}\n}\n", vVar, vVar)
}

// emitTryReadNullableUint writes code that reads a nullable unsigned wire value
// into vVar and nullVar.
func emitTryReadNullableUint(b *strings.Builder, vVar, nullVar string) {
	fmt.Fprintf(b, "%s, %s, ok := r.TryReadNullableUint()\nif !ok {\n\tvar err error\n\tif %s, %s, err = r.ReadNullableUintSlow(); err != nil {\n\t\treturn err\n\t}\n}\n", vVar, nullVar, vVar, nullVar)
}

// emitTryReadInt writes code that reads a signed wire value into vVar.
func emitTryReadInt(b *strings.Builder, vVar string) {
	fmt.Fprintf(b, "%s, ok := r.TryReadInt()\nif !ok {\n\tvar err error\n\tif %s, err = r.ReadIntSlow(); err != nil {\n\t\treturn err\n\t}\n}\n", vVar, vVar)
}

// emitTryReadNullableInt writes code that reads a nullable signed wire value
// into vVar and nullVar.
func emitTryReadNullableInt(b *strings.Builder, vVar, nullVar string) {
	fmt.Fprintf(b, "%s, %s, ok := r.TryReadNullableInt()\nif !ok {\n\tvar err error\n\tif %s, %s, err = r.ReadNullableIntSlow(); err != nil {\n\t\treturn err\n\t}\n}\n", vVar, nullVar, vVar, nullVar)
}

// emitInlineUint emits a specialized decode block for an unsigned scalar field
// (or sequence length) in pmapNone / pmapUint64 segments.
func emitInlineUint(op ast.OpKind, typ ast.BaseType, optional, hasInit bool, initExpr, slot string, assign func(valExpr string) string) string {
	var b strings.Builder
	switch op {
	case ast.NoOp:
		b.WriteString("{\n")
		if optional {
			emitTryReadNullableUint(&b, "v", "null")
			b.WriteString("if !null {\n")
			b.WriteString(assign("v"))
			b.WriteString("\n}\n")
		} else {
			emitTryReadUint(&b, "v")
			b.WriteString(assign("v"))
			b.WriteString("\n")
		}
		b.WriteString("}")

	case ast.Default:
		b.WriteString("if pm >= 1<<63 {\n")
		if optional {
			emitTryReadNullableUint(&b, "v", "null")
			b.WriteString("if !null {\n")
			b.WriteString(assign("v"))
			b.WriteString("\n}\n")
		} else {
			emitTryReadUint(&b, "v")
			b.WriteString(assign("v"))
			b.WriteString("\n")
		}
		if hasInit {
			b.WriteString("} else {\n")
			b.WriteString(assign(initExpr))
			b.WriteString("\n}\n")
		} else if !optional {
			b.WriteString("} else {\nreturn fastcore.ErrD5\n}\n")
		} else {
			b.WriteString("}\n")
		}
		b.WriteString("pm <<= 1")

	case ast.Copy, ast.Increment:
		b.WriteString("if pm >= 1<<63 {\n")
		if optional {
			emitTryReadNullableUint(&b, "v", "null")
			fmt.Fprintf(&b, "if null {\nd.%s.State = fastcore.Empty\n} else {\nd.%s.State, d.%s.Val = fastcore.Assigned, v\n%s\n}\n", slot, slot, slot, assign("v"))
		} else {
			emitTryReadUint(&b, "v")
			fmt.Fprintf(&b, "d.%s.State, d.%s.Val = fastcore.Assigned, v\n%s\n", slot, slot, assign("v"))
		}
		fmt.Fprintf(&b, "} else if d.%s.State == fastcore.Assigned {\n", slot)
		if op == ast.Increment {
			if typ == ast.UInt32 {
				fmt.Fprintf(&b, "d.%s.Val = (d.%s.Val + 1) & 0xFFFFFFFF\n", slot, slot)
			} else {
				fmt.Fprintf(&b, "d.%s.Val++\n", slot)
			}
		}
		b.WriteString(assign("d." + slot + ".Val"))
		b.WriteString("\n")
		if optional {
			fmt.Fprintf(&b, "} else if d.%s.State == fastcore.Undefined {\n", slot)
		} else {
			b.WriteString("} else {\n")
		}
		fmt.Fprintf(&b, "v, present, err := fastcore.ResolveUintAbsent(%t, %t, %s, &d.%s)\nif err != nil {\nreturn err\n}\nif present {\n%s\n}\n}\npm <<= 1", optional, hasInit, initExpr, slot, assign("v"))

	case ast.Delta:
		b.WriteString("{\n")
		if optional {
			emitTryReadNullableInt(&b, "dv", "null")
			b.WriteString("if !null {\n")
		} else {
			emitTryReadInt(&b, "dv")
		}
		fmt.Fprintf(&b, "var base uint64\nif d.%s.State == fastcore.Assigned {\nbase = d.%s.Val\n} else {\nvar err error\nif base, err = fastcore.ResolveUintDeltaBase(&d.%s, %t, %s); err != nil {\nreturn err\n}\n}\nv := uint64(int64(base) + dv)\nd.%s.State, d.%s.Val = fastcore.Assigned, v\n%s\n", slot, slot, slot, hasInit, initExpr, slot, slot, assign("v"))
		if optional {
			b.WriteString("}\n}")
		} else {
			b.WriteString("}")
		}
	}
	return b.String()
}

// emitInlineInt emits a specialized decode block for a signed integer or
// timestamp field in pmapNone / pmapUint64 segments.
func emitInlineInt(op ast.OpKind, typ ast.BaseType, optional, hasInit bool, initExpr, slot string, assign func(valExpr string) string) string {
	var b strings.Builder
	switch op {
	case ast.NoOp:
		b.WriteString("{\n")
		if optional {
			emitTryReadNullableInt(&b, "v", "null")
			b.WriteString("if !null {\n")
			b.WriteString(assign("v"))
			b.WriteString("\n}\n")
		} else {
			emitTryReadInt(&b, "v")
			b.WriteString(assign("v"))
			b.WriteString("\n")
		}
		b.WriteString("}")

	case ast.Default:
		b.WriteString("if pm >= 1<<63 {\n")
		if optional {
			emitTryReadNullableInt(&b, "v", "null")
			b.WriteString("if !null {\n")
			b.WriteString(assign("v"))
			b.WriteString("\n}\n")
		} else {
			emitTryReadInt(&b, "v")
			b.WriteString(assign("v"))
			b.WriteString("\n")
		}
		if hasInit {
			b.WriteString("} else {\n")
			b.WriteString(assign(initExpr))
			b.WriteString("\n}\n")
		} else if !optional {
			b.WriteString("} else {\nreturn fastcore.ErrD5\n}\n")
		} else {
			b.WriteString("}\n")
		}
		b.WriteString("pm <<= 1")

	case ast.Copy, ast.Increment:
		b.WriteString("if pm >= 1<<63 {\n")
		if optional {
			emitTryReadNullableInt(&b, "v", "null")
			fmt.Fprintf(&b, "if null {\nd.%s.State = fastcore.Empty\n} else {\nd.%s.State, d.%s.Val = fastcore.Assigned, v\n%s\n}\n", slot, slot, slot, assign("v"))
		} else {
			emitTryReadInt(&b, "v")
			fmt.Fprintf(&b, "d.%s.State, d.%s.Val = fastcore.Assigned, v\n%s\n", slot, slot, assign("v"))
		}
		fmt.Fprintf(&b, "} else if d.%s.State == fastcore.Assigned {\n", slot)
		if op == ast.Increment {
			if typ == ast.Int32 {
				fmt.Fprintf(&b, "d.%s.Val = int64(int32(d.%s.Val + 1))\n", slot, slot)
			} else {
				fmt.Fprintf(&b, "d.%s.Val++\n", slot)
			}
		}
		b.WriteString(assign("d." + slot + ".Val"))
		b.WriteString("\n")
		if optional {
			fmt.Fprintf(&b, "} else if d.%s.State == fastcore.Undefined {\n", slot)
		} else {
			b.WriteString("} else {\n")
		}
		fmt.Fprintf(&b, "v, present, err := fastcore.ResolveIntAbsent(%t, %t, %s, &d.%s)\nif err != nil {\nreturn err\n}\nif present {\n%s\n}\n}\npm <<= 1", optional, hasInit, initExpr, slot, assign("v"))

	case ast.Delta:
		b.WriteString("{\n")
		if optional {
			emitTryReadNullableInt(&b, "dv", "null")
			b.WriteString("if !null {\n")
		} else {
			emitTryReadInt(&b, "dv")
		}
		fmt.Fprintf(&b, "var base int64\nif d.%s.State == fastcore.Assigned {\nbase = d.%s.Val\n} else {\nvar err error\nif base, err = fastcore.ResolveIntDeltaBase(&d.%s, %t, %s); err != nil {\nreturn err\n}\n}\nv := base + dv\nd.%s.State, d.%s.Val = fastcore.Assigned, v\n%s\n", slot, slot, slot, hasInit, initExpr, slot, slot, assign("v"))
		if optional {
			b.WriteString("}\n}")
		} else {
			b.WriteString("}")
		}
	}
	return b.String()
}

// emitInlineDecimalNone emits a specialized decode block for a decimal field
// with OpNone.
func emitInlineDecimalNone(field string, optional bool) string {
	var b strings.Builder
	b.WriteString("{\n")
	if optional {
		emitTryReadNullableInt(&b, "exp", "null")
		b.WriteString("if !null {\n")
		emitTryReadInt(&b, "mant")
		fmt.Fprintf(&b, "m.%s = fastcore.Decimal{Mant: mant, Exp: int32(exp)}\nm.Has%s = true\n}\n}", field, field)
	} else {
		emitTryReadInt(&b, "exp")
		emitTryReadInt(&b, "mant")
		fmt.Fprintf(&b, "m.%s = fastcore.Decimal{Mant: mant, Exp: int32(exp)}\n}", field)
	}
	return b.String()
}

// emitInlineDecimalDefault emits a specialized decode block for a decimal field
// with OpDefault in a uint64-PMAP segment.
func emitInlineDecimalDefault(field string, optional, hasInit bool, initMant, initExp string) string {
	var b strings.Builder
	b.WriteString("if pm >= 1<<63 {\n")
	b.WriteString(emitInlineDecimalNone(field, optional))
	b.WriteString("\n")
	if hasInit {
		fmt.Fprintf(&b, "} else {\nm.%s = fastcore.Decimal{Mant: %s, Exp: %s}\n", field, initMant, initExp)
		if optional {
			fmt.Fprintf(&b, "m.Has%s = true\n", field)
		}
		b.WriteString("}\n")
	} else if !optional {
		b.WriteString("} else {\nreturn fastcore.ErrD5\n}\n")
	} else {
		b.WriteString("}\n")
	}
	b.WriteString("pm <<= 1")
	return b.String()
}

// emitInlineDecimalDelta emits a specialized decode block for a decimal field
// with OpDelta.
func emitInlineDecimalDelta(field string, optional, hasInit bool, initMant, initExp, slot string) string {
	var b strings.Builder
	b.WriteString("{\n")
	if optional {
		emitTryReadNullableInt(&b, "dExp", "null")
		b.WriteString("if !null {\n")
	} else {
		emitTryReadInt(&b, "dExp")
	}
	emitTryReadInt(&b, "dMant")
	fmt.Fprintf(&b, "var baseMant int64\nvar baseExp int32\nif d.%s.State == fastcore.Assigned {\nbaseMant, baseExp = d.%s.Mant, d.%s.Exp\n} else {\nvar err error\nif baseMant, baseExp, err = fastcore.ResolveDecimalDeltaBase(&d.%s, %t, %s, %s); err != nil {\nreturn err\n}\n}\nmant := baseMant + dMant\nexp := baseExp + int32(dExp)\nd.%s.State, d.%s.Mant, d.%s.Exp = fastcore.Assigned, mant, exp\nm.%s = fastcore.Decimal{Mant: mant, Exp: exp}\n",
		slot, slot, slot, slot, hasInit, initMant, initExp, slot, slot, slot, field)
	if optional {
		fmt.Fprintf(&b, "m.Has%s = true\n}\n}", field)
	} else {
		b.WriteString("}")
	}
	return b.String()
}

// emitInlineDecimalIndividual emits a specialized decode block for a decimal
// with individual exponent and mantissa operators in pmapNone / pmapUint64.
func emitInlineDecimalIndividual(field string, optional bool, expOp ast.OpKind, expHas bool, expInit, expSlot string, mantOp ast.OpKind, mantHas bool, mantInit, mantSlot string) string {
	emitMant := func(expExpr string) string {
		var mb strings.Builder
		mb.WriteString("expVal := int32(" + expExpr + ")\n")
		if mantOp == ast.Constant {
			fmt.Fprintf(&mb, "m.%s = fastcore.Decimal{Mant: %s, Exp: expVal}\n", field, mantInit)
			if optional {
				fmt.Fprintf(&mb, "m.Has%s = true\n", field)
			}
			return mb.String()
		}
		mantBody := emitInlineInt(mantOp, ast.Int64, false, mantHas, mantInit, mantSlot, func(mExpr string) string {
			if optional {
				return fmt.Sprintf("m.%s = fastcore.Decimal{Mant: %s, Exp: expVal}\nm.Has%s = true", field, mExpr, field)
			}
			return fmt.Sprintf("m.%s = fastcore.Decimal{Mant: %s, Exp: expVal}", field, mExpr)
		})
		mb.WriteString(mantBody)
		return mb.String()
	}

	if expOp == ast.Constant {
		if optional {
			var b strings.Builder
			b.WriteString("if pm >= 1<<63 {\npm <<= 1\n")
			b.WriteString(emitMant(expInit))
			b.WriteString("\n} else {\npm <<= 1\n}")
			return b.String()
		}
		return "{\n" + emitMant(expInit) + "\n}"
	}
	// Note: when optional, the mantissa's PMAP bit (if any) is ONLY consumed if
	// the exponent is present (§10.5.1). That means the exponent's PMAP shift
	// must happen BEFORE emitMant runs!
	return emitInlineIntThen(expOp, ast.Int32, optional, expHas, expInit, expSlot, emitMant)
}

// emitInlineBytesNone emits a specialized decode block for a string or byte-vector
// field with OpNone.
func emitInlineBytesNone(field string, typ ast.BaseType, optional, stringBytes bool) string {
	var b strings.Builder
	switch typ {
	case ast.ASCIIString:
		b.WriteString("{\n")
		if stringBytes {
			if optional {
				fmt.Fprintf(&b, "v, null, ok := r.TryReadNullableASCIIInto(m.%s)\nif !ok {\n\tvar err error\n\tif v, null, err = r.ReadNullableASCIIInto(m.%s); err != nil {\n\t\treturn err\n\t}\n}\n", field, field)
				fmt.Fprintf(&b, "if !null {\n\tm.%s = v\n\tm.Has%s = true\n}\n}", field, field)
			} else {
				fmt.Fprintf(&b, "v, ok := r.TryReadASCIIInto(m.%s)\nif !ok {\n\tvar err error\n\tif v, err = r.ReadASCIIInto(m.%s); err != nil {\n\t\treturn err\n\t}\n}\n", field, field)
				fmt.Fprintf(&b, "m.%s = v\n}", field)
			}
		} else {
			if optional {
				b.WriteString("v, null, ok := r.TryReadNullableASCII()\nif !ok {\n\tvar err error\n\tif v, null, err = r.ReadNullableASCII(); err != nil {\n\t\treturn err\n\t}\n}\n")
				fmt.Fprintf(&b, "if !null {\n\tm.%s = v\n\tm.Has%s = true\n}\n}", field, field)
			} else {
				b.WriteString("v, ok := r.TryReadASCII()\nif !ok {\n\tvar err error\n\tif v, err = r.ReadASCII(); err != nil {\n\t\treturn err\n\t}\n}\n")
				fmt.Fprintf(&b, "m.%s = v\n}", field)
			}
		}
	case ast.ByteVector, ast.UnicodeString:
		assign := "v"
		if typ == ast.UnicodeString && !stringBytes {
			assign = "string(v)"
		}
		b.WriteString("{\n")
		if optional {
			b.WriteString("v, null, err := r.ReadNullableByteVector()\nif err != nil {\n\treturn err\n}\n")
			fmt.Fprintf(&b, "if !null {\n\tm.%s = %s\n\tm.Has%s = true\n}\n}", field, assign, field)
		} else {
			b.WriteString("v, ok := r.TryReadByteVector()\nif !ok {\n\tvar err error\n\tif v, err = r.ReadByteVector(); err != nil {\n\t\treturn err\n\t}\n}\n")
			fmt.Fprintf(&b, "m.%s = %s\n}", field, assign)
		}
	}
	return b.String()
}

// emitInlineIntThen mirrors emitInlineInt, except the exponent's PMAP shift
// happens before calling onPresent so a nested mantissa operator reads the
// next PMAP bit in order.
func emitInlineIntThen(op ast.OpKind, typ ast.BaseType, optional, hasInit bool, initExpr, slot string, onPresent func(valExpr string) string) string {
	switch op {
	case ast.NoOp, ast.Delta:
		return emitInlineInt(op, typ, optional, hasInit, initExpr, slot, onPresent)
	case ast.Default:
		var b strings.Builder
		b.WriteString("if expBit := pm >= 1<<63; expBit {\npm <<= 1\n")
		if optional {
			emitTryReadNullableInt(&b, "v", "null")
			b.WriteString("if !null {\n")
			b.WriteString(onPresent("v"))
			b.WriteString("\n}\n")
		} else {
			emitTryReadInt(&b, "v")
			b.WriteString(onPresent("v"))
			b.WriteString("\n")
		}
		b.WriteString("} else {\npm <<= 1\n")
		if hasInit {
			b.WriteString(onPresent(initExpr))
			b.WriteString("\n")
		} else if !optional {
			b.WriteString("return fastcore.ErrD5\n")
		}
		b.WriteString("}")
		return b.String()
	case ast.Copy, ast.Increment:
		var b strings.Builder
		b.WriteString("if expBit := pm >= 1<<63; expBit {\npm <<= 1\n")
		if optional {
			emitTryReadNullableInt(&b, "v", "null")
			fmt.Fprintf(&b, "if null {\nd.%s.State = fastcore.Empty\n} else {\nd.%s.State, d.%s.Val = fastcore.Assigned, v\n%s\n}\n", slot, slot, slot, onPresent("v"))
		} else {
			emitTryReadInt(&b, "v")
			fmt.Fprintf(&b, "d.%s.State, d.%s.Val = fastcore.Assigned, v\n%s\n", slot, slot, onPresent("v"))
		}
		fmt.Fprintf(&b, "} else {\npm <<= 1\nif d.%s.State == fastcore.Assigned {\n", slot)
		if op == ast.Increment {
			if typ == ast.Int32 {
				fmt.Fprintf(&b, "d.%s.Val = int64(int32(d.%s.Val + 1))\n", slot, slot)
			} else {
				fmt.Fprintf(&b, "d.%s.Val++\n", slot)
			}
		}
		b.WriteString(onPresent("d." + slot + ".Val"))
		b.WriteString("\n")
		if optional {
			fmt.Fprintf(&b, "} else if d.%s.State == fastcore.Undefined {\n", slot)
		} else {
			b.WriteString("} else {\n")
		}
		fmt.Fprintf(&b, "v, present, err := fastcore.ResolveIntAbsent(%t, %t, %s, &d.%s)\nif err != nil {\nreturn err\n}\nif present {\n%s\n}\n}\n}", optional, hasInit, initExpr, slot, onPresent("v"))
		return b.String()
	}
	return ""
}
