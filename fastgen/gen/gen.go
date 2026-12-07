// Package gen emits Go source from a parsed FAST template AST. For each
// template it generates a message struct (one Go field per template field) and
// a stateful decoder type holding the operator dictionaries; the decoder's
// Decode method reads a presence map and decodes each field via fastcore calls.
//
// Generated decoders are reusable across messages: the dictionary slots persist
// (that is what the copy/increment/delta/tail operators read), and the caller
// owns the message struct that fields decode into.
//
// Layout lives in templates.go; this file makes the decisions (operator/type
// dispatch, slot collection, initial-value conversion) and fills the views.
package gen

import (
	"fmt"
	"go/format"
	"sort"
	"strconv"
	"strings"

	"github.com/iamd3vil/gofastdecoder/fastgen/ast"
)

const (
	pmapNone   = 0
	pmapUint64 = 1
	pmapFull   = 2
)

// Options controls optional code generation behavior.
type Options struct {
	// StringBytes emits ASCII and Unicode string fields as []byte instead of
	// string so multi-byte strings decode into reusable buffers with zero
	// allocations once message buffers are warm.
	StringBytes bool
}

// Generate produces formatted Go source for schema s in package pkg.
func Generate(s *ast.Schema, pkg string) ([]byte, error) {
	return GenerateWithOptions(s, pkg, Options{})
}

// GenerateWithOptions produces formatted Go source for schema s in package pkg
// using opts.
func GenerateWithOptions(s *ast.Schema, pkg string, opts Options) ([]byte, error) {
	g := &generator{
		opts:     opts,
		imports:  map[string]bool{"github.com/iamd3vil/gofastdecoder/fastcore": true},
		enumSeen: map[string]bool{},
	}

	routerPMAP64 := true
	for _, t := range s.Templates {
		if segmentPMAPBits(t.Instructions) > 62 {
			routerPMAP64 = false
			break
		}
	}

	blocks := make([]string, 0, len(s.Templates)+2)
	var routerTemplates []routerEntry
	for _, t := range s.Templates {
		topMode := pmapNone
		if bits := segmentPMAPBits(t.Instructions); bits > 0 {
			if routerPMAP64 {
				topMode = pmapUint64
			} else {
				topMode = pmapFull
			}
		}
		blk, err := g.templateBlock(t, topMode)
		if err != nil {
			return nil, fmt.Errorf("template %q: %w", t.Name, err)
		}
		blocks = append(blocks, blk)
		routerTemplates = append(routerTemplates, routerEntry{Name: exported(t.Name), ID: t.ID, PMAPMode: topMode})
	}

	// Typed enum/set declarations (collected while emitting fields), before
	// their first use.
	if len(g.enums) > 0 {
		enumBlock, err := render("enums", struct{ Enums []enumView }{buildEnumViews(g.enums)})
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, enumBlock)
	}

	// A Router over all templates: dispatches on the template id (PMAP bit 0).
	if len(routerTemplates) > 0 {
		g.imports["fmt"] = true
		router, err := render("router", struct {
			UsePMAP64 bool
			Templates []routerEntry
		}{UsePMAP64: routerPMAP64, Templates: routerTemplates})
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, router)
	}

	imports := make([]string, 0, len(g.imports))
	for imp := range g.imports {
		imports = append(imports, imp)
	}
	sort.Strings(imports)

	var out strings.Builder
	if err := codeTemplates.ExecuteTemplate(&out, "file", fileView{
		Pkg: pkg, Imports: imports, Blocks: blocks,
	}); err != nil {
		return nil, err
	}

	src, err := format.Source([]byte(out.String()))
	if err != nil {
		return []byte(out.String()), fmt.Errorf("gofmt generated source: %w", err)
	}
	return src, nil
}

type generator struct {
	opts       Options
	imports    map[string]bool
	slots      []slotDecl // accumulated for the template currently being emitted
	pmaps      []string   // nested-segment PMAP buffer field names for the current template
	topDecoder string     // receiver type name for the current template's methods
	methods    []string   // rendered method bodies for the current template
	enums      []enumType // enum/set types to emit, in first-seen order
	enumSeen   map[string]bool
}

type slotDecl struct{ Name, Type string }

// enumType is a generated Go named type for an enum or set field.
type enumType struct {
	Name     string
	Elements []ast.Element
}

// enumView is the rendered form: a type name plus fully-formed const declaration
// lines (e.g. "ColorsRed Colors = 0").
type enumView struct {
	Name   string
	Consts []string
}

// buildEnumViews turns collected enum types into render views, naming each
// constant <Type><Label> and de-duplicating names within a type.
func buildEnumViews(enums []enumType) []enumView {
	views := make([]enumView, 0, len(enums))
	for _, e := range enums {
		seen := make(map[string]bool, len(e.Elements))
		consts := make([]string, 0, len(e.Elements))
		for _, el := range e.Elements {
			cname := e.Name + exported(el.Label)
			if seen[cname] {
				cname = fmt.Sprintf("%s_%d", cname, el.Value) // disambiguate clashes
			}
			seen[cname] = true
			consts = append(consts, fmt.Sprintf("%s %s = %d", cname, e.Name, el.Value))
		}
		views = append(views, enumView{Name: e.Name, Consts: consts})
	}
	return views
}

// routerEntry is one template the generated Router can dispatch to.
type routerEntry struct {
	Name     string
	ID       uint32
	PMAPMode int
}

// --- views passed to templates.go ---

type fileView struct {
	Pkg     string
	Imports []string
	Blocks  []string
}
type structView struct {
	Name   string
	Fields []structFieldView
}
type structFieldView struct {
	Name, Type string
	Optional   bool
}
type decoderView struct {
	Name            string
	NeedsTopPMAPBuf bool
	Pmaps           []string
	Slots           []slotDecl
}

// templateBlock renders the structs, decoder, and decode methods for one template.
func (g *generator) templateBlock(t *ast.Template, topMode int) (string, error) {
	name := exported(t.Name)
	g.slots = g.slots[:0]
	g.pmaps = g.pmaps[:0]
	g.methods = g.methods[:0]
	g.topDecoder = name

	var structs strings.Builder
	if err := g.renderStructs(&structs, name, t.Instructions); err != nil {
		return "", err
	}
	if err := g.renderMethod(name, t.Instructions, true, topMode, ""); err != nil {
		return "", err
	}

	var out strings.Builder
	out.WriteString(structs.String())
	if err := codeTemplates.ExecuteTemplate(&out, "decoder", decoderView{
		Name:            name,
		NeedsTopPMAPBuf: topMode == pmapFull,
		Pmaps:           g.pmaps,
		Slots:           g.slots,
	}); err != nil {
		return "", err
	}
	out.WriteString("\n")
	for _, m := range g.methods {
		out.WriteString(m)
		out.WriteString("\n")
	}
	if err := codeTemplates.ExecuteTemplate(&out, "decodeEntry", struct {
		Name     string
		PMAPMode int
		Slots    []slotDecl
	}{Name: name, PMAPMode: topMode, Slots: g.slots}); err != nil {
		return "", err
	}
	return out.String(), nil
}

// renderStructs emits the struct type for instrs (recursing into nested
// element/group types first) into w.
func (g *generator) renderStructs(w *strings.Builder, name string, instrs []ast.Instruction) error {
	for _, in := range instrs {
		switch x := in.(type) {
		case *ast.Sequence:
			if err := g.renderStructs(w, name+exported(x.Name)+"Elem", x.Instructions); err != nil {
				return err
			}
		case *ast.Group:
			if err := g.renderStructs(w, name+exported(x.Name), x.Instructions); err != nil {
				return err
			}
		}
	}

	sv := structView{Name: name}
	for _, in := range instrs {
		switch x := in.(type) {
		case *ast.Field:
			if x.Type == ast.BitGroup {
				// Bit-group sub-fields are flattened into the parent struct.
				for _, bf := range x.BitFields {
					gt, err := goType(bf)
					if err != nil {
						return err
					}
					sv.Fields = append(sv.Fields, structFieldView{Name: exported(bf.Name), Type: gt})
				}
				continue
			}
			gt, err := g.goFieldType(x, name)
			if err != nil {
				return err
			}
			if x.Type == ast.Timestamp {
				g.imports["time"] = true
			}
			sv.Fields = append(sv.Fields, structFieldView{Name: exported(x.Name), Type: gt, Optional: x.Presence == ast.Optional})
		case *ast.Sequence:
			sv.Fields = append(sv.Fields, structFieldView{Name: exported(x.Name), Type: "[]" + name + exported(x.Name) + "Elem"})
		case *ast.Group:
			sv.Fields = append(sv.Fields, structFieldView{Name: exported(x.Name), Type: name + exported(x.Name), Optional: x.Presence == ast.Optional})
		}
	}
	if err := codeTemplates.ExecuteTemplate(w, "struct", sv); err != nil {
		return err
	}
	w.WriteString("\n")
	return nil
}

// renderMethod renders one segment's decode method (recursing into nested
// sequences/groups, whose methods are appended to g.methods). A top-level
// template body receives its presence map from the caller (Router or Decode);
// a nested segment reads its own when it needs one.
func (g *generator) renderMethod(slotPrefix string, instrs []ast.Instruction, topLevel bool, pmMode int, bufName string) error {
	steps := make([]string, 0, len(instrs))
	var nested []func() error
	usesPMBit := false
	for i := 0; i < len(instrs); {
		if pmMode == pmapUint64 && isOptionalDefaultNoInit(instrs[i]) {
			j := i + 1
			for j < len(instrs) && isOptionalDefaultNoInit(instrs[j]) {
				j++
			}
			if k := j - i; k >= 3 {
				var grp strings.Builder
				fmt.Fprintf(&grp, "if pm>>%d != 0 {\n", 64-k)
				for idx := i; idx < j; idx++ {
					step, sub, err := g.step(slotPrefix, instrs[idx], pmMode)
					if err != nil {
						return err
					}
					if strings.Contains(step, "pmBit =") {
						usesPMBit = true
					}
					grp.WriteString(step)
					grp.WriteString("\n")
					if sub != nil {
						nested = append(nested, sub)
					}
				}
				fmt.Fprintf(&grp, "} else {\npm <<= %d\n}", k)
				steps = append(steps, grp.String())
				i = j
				continue
			}
		}
		step, sub, err := g.step(slotPrefix, instrs[i], pmMode)
		if err != nil {
			return err
		}
		if strings.Contains(step, "pmBit =") {
			usesPMBit = true
		}
		steps = append(steps, step)
		if sub != nil {
			nested = append(nested, sub)
		}
		i++
	}

	resets := optionalHasFields(instrs)

	var body strings.Builder
	var err error
	if topLevel {
		err = codeTemplates.ExecuteTemplate(&body, "methodTop", struct {
			Recv, Name, Struct string
			PMAPMode           int
			UsesPMBit          bool
			Resets, Steps      []string
		}{Recv: g.topDecoder, Name: "decode" + slotPrefix, Struct: slotPrefix, PMAPMode: pmMode, UsesPMBit: usesPMBit, Resets: resets, Steps: steps})
	} else {
		err = codeTemplates.ExecuteTemplate(&body, "methodNested", struct {
			Recv, Name, Struct, Buf string
			PMAPMode                int
			UsesPMBit               bool
			Resets, Steps           []string
		}{Recv: g.topDecoder, Name: "decode" + slotPrefix, Struct: slotPrefix, Buf: bufName, PMAPMode: pmMode, UsesPMBit: usesPMBit, Resets: resets, Steps: steps})
	}
	if err != nil {
		return err
	}
	g.methods = append(g.methods, body.String())

	for _, fn := range nested {
		if err := fn(); err != nil {
			return err
		}
	}
	return nil
}

// optionalHasFields returns the exported Has-flag field names for the optional
// fields and groups directly in instrs. The decode method clears these at the
// start so a reused message struct does not report a field as present when it
// is absent in the current message.
func optionalHasFields(instrs []ast.Instruction) []string {
	var out []string
	for _, in := range instrs {
		switch x := in.(type) {
		case *ast.Field:
			if x.Presence == ast.Optional && x.Type != ast.BitGroup {
				out = append(out, "Has"+exported(x.Name))
			}
		case *ast.Group:
			if x.Presence == ast.Optional {
				out = append(out, "Has"+exported(x.Name))
			}
		}
	}
	return out
}

// nestedMethod renders a nested segment's method, registering a PMAP buffer
// field only when the segment carries a >63-bit presence map on the wire.
func (g *generator) nestedMethod(slotPrefix string, instrs []ast.Instruction) error {
	bits := segmentPMAPBits(instrs)
	if bits == 0 {
		return g.renderMethod(slotPrefix, instrs, false, pmapNone, "")
	}
	if bits <= 63 {
		return g.renderMethod(slotPrefix, instrs, false, pmapUint64, "")
	}
	buf := "pmap_" + sanitize(slotPrefix)
	g.pmaps = append(g.pmaps, buf)
	return g.renderMethod(slotPrefix, instrs, false, pmapFull, buf)
}

// opUsesPMAPBit reports whether a field operator occupies a presence-map bit
// (§6.3): constant only when the field is optional; default, copy, increment,
// and tail always; none and delta never.
func opUsesPMAPBit(k ast.OpKind, optional bool) bool {
	switch k {
	case ast.Constant:
		return optional
	case ast.Default, ast.Copy, ast.Increment, ast.Tail:
		return true
	default: // NoOp, Delta
		return false
	}
}

// segmentPMAPBits returns the maximum number of presence-map bits that the
// instructions directly in this segment can consume.
func segmentPMAPBits(instrs []ast.Instruction) int {
	n := 0
	for _, in := range instrs {
		switch x := in.(type) {
		case *ast.Field:
			optional := x.Presence == ast.Optional
			if x.Exponent != nil || x.Mantissa != nil {
				if x.Exponent != nil && opUsesPMAPBit(x.Exponent.Kind, optional) {
					n++
				}
				if x.Mantissa != nil && opUsesPMAPBit(x.Mantissa.Kind, false) {
					n++
				}
			} else if opUsesPMAPBit(x.Op.Kind, optional) {
				n++
			}
		case *ast.Group:
			if x.Presence == ast.Optional {
				n++
			}
		case *ast.Sequence:
			if x.Length != nil && opUsesPMAPBit(x.Length.Op.Kind, x.Presence == ast.Optional) {
				n++
			}
		}
	}
	return n
}

// step renders the decode statement for one instruction, returning the rendered
// text and (for sequences/groups) a closure that renders the nested method.
func (g *generator) step(slotPrefix string, in ast.Instruction, pmMode int) (string, func() error, error) {
	switch x := in.(type) {
	case *ast.Field:
		s, err := g.fieldStep(slotPrefix, x, pmMode)
		return s, nil, err
	case *ast.Group:
		gname := exported(x.Name)
		s, err := render("group", struct {
			Field, Method       string
			Optional, UsePMAP64 bool
		}{Field: gname, Method: slotPrefix + gname, Optional: x.Presence == ast.Optional, UsePMAP64: pmMode == pmapUint64})
		return s, func() error { return g.nestedMethod(slotPrefix+gname, x.Instructions) }, err
	case *ast.Sequence:
		return g.sequenceStep(slotPrefix, x, pmMode)
	case *ast.TemplateRef:
		// In-file static refs are inlined by the parser. A dynamic ref or an
		// unresolved (cross-file) static ref reaches here unhandled.
		if x.Dynamic {
			return "", nil, fmt.Errorf("dynamic templateRef not yet supported")
		}
		return "", nil, fmt.Errorf("unresolved templateRef %q (target not in this template set)", x.Name)
	}
	return "", nil, fmt.Errorf("unsupported instruction %T", in)
}

func (g *generator) sequenceStep(slotPrefix string, s *ast.Sequence, pmMode int) (string, func() error, error) {
	sname := exported(s.Name)
	elem := slotPrefix + sname + "Elem"
	lenField := s.Length
	if lenField == nil {
		lenField = &ast.Field{Name: s.Name + "Length", Type: ast.UInt32, Presence: s.Presence}
	}
	if lenField.Op.Kind == ast.Constant {
		hasInit, initExpr, err := uintInitial(lenField)
		if err != nil {
			return "", nil, err
		}
		if !hasInit {
			return "", nil, fmt.Errorf("sequence %q: constant length without a value", s.Name)
		}
		out, err := render("sequenceConstant", struct {
			Field, Elem, Len    string
			Optional, UsePMAP64 bool
		}{Field: sname, Elem: elem, Len: initExpr, Optional: s.Presence == ast.Optional, UsePMAP64: pmMode == pmapUint64})
		return out, func() error { return g.nestedMethod(elem, s.Instructions) }, err
	}
	var lenSlot string
	if opUsesSlot(lenField.Op.Kind) {
		lenSlot = g.addSlot(slotPrefix+sname+"Len", lenField)
	}
	hasInit, initExpr, err := uintInitial(lenField)
	if err != nil {
		return "", nil, err
	}
	// The rendered sequence rejects an out-of-range length with a formatted
	// error.
	g.imports["fmt"] = true
	if pmMode != pmapFull {
		decodeLen := emitInlineUint(lenField.Op.Kind, lenField.Type, s.Presence == ast.Optional, hasInit, initExpr, lenSlot, func(v string) string {
			return fmt.Sprintf("n = %s\npresent = true", v)
		})
		out, err := render("sequenceInline", struct {
			Field, Elem, DecodeLen string
		}{Field: sname, Elem: elem, DecodeLen: decodeLen})
		return out, func() error { return g.nestedMethod(elem, s.Instructions) }, err
	}
	call, popPMAP := uintDecodeCall(lenField.Op.Kind, lenField.Type, s.Presence == ast.Optional, hasInit, initExpr, lenSlot, pmMode)
	out, err := render("sequence", struct {
		Field, Elem, Call string
		PopPMAP           bool
	}{Field: sname, Elem: elem, Call: call, PopPMAP: popPMAP})
	return out, func() error { return g.nestedMethod(elem, s.Instructions) }, err
}

// fieldStep renders the decode statement for a scalar/string/binary field.
func (g *generator) fieldStep(slotPrefix string, f *ast.Field, pmMode int) (string, error) {
	fname := exported(f.Name)
	optional := f.Presence == ast.Optional

	switch f.Type {
	case ast.Int32, ast.Int64, ast.Timestamp:
		if f.Op.Kind == ast.Constant {
			hasInit, initExpr, err := intInitial(f)
			if err != nil {
				return "", err
			}
			if !hasInit {
				return "", fmt.Errorf("field %q: constant without a value", f.Name)
			}
			assign := initExpr
			if f.Type == ast.Timestamp {
				assign = timestampExpr(initExpr, f.Unit)
			}
			return render("fieldConstant", struct {
				Field, Assign       string
				Optional, UsePMAP64 bool
			}{Field: fname, Assign: assign, Optional: optional, UsePMAP64: pmMode == pmapUint64})
		}
		var slot string
		if opUsesSlot(f.Op.Kind) {
			slot = g.addSlot(slotPrefix+fname, f)
		}
		hasInit, initExpr, err := intInitial(f)
		if err != nil {
			return "", err
		}
		if pmMode != pmapFull {
			return emitInlineInt(f.Op.Kind, f.Type, optional, hasInit, initExpr, slot, func(v string) string {
				rhs := v
				if f.Type == ast.Timestamp {
					rhs = timestampExpr(v, f.Unit)
				}
				if optional {
					return fmt.Sprintf("m.%s = %s\nm.Has%s = true", fname, rhs, fname)
				}
				return fmt.Sprintf("m.%s = %s", fname, rhs)
			}), nil
		}
		call, popPMAP := intDecodeCall(f.Op.Kind, widthExpr(f.Type), optional, hasInit, initExpr, slot, pmMode)
		return render("fieldInt", struct {
			Field, Call, Unit                       string
			Optional, HasInit, IsTimestamp, PopPMAP bool
		}{Field: fname, Call: call, Unit: unitExpr(f.Unit),
			Optional: optional, HasInit: hasInit, IsTimestamp: f.Type == ast.Timestamp, PopPMAP: popPMAP})

	case ast.UInt32, ast.UInt64, ast.Enum, ast.Set, ast.Boolean:
		hasInit, initExpr, err := uintInitial(f)
		if err != nil {
			return "", err
		}
		wrap := func(v string) string { return v }
		switch f.Type {
		case ast.Boolean:
			wrap = func(v string) string { return "fastcore.Bool(" + v + ")" }
		case ast.Enum, ast.Set:
			et := g.enumTypeName(f, slotPrefix)
			wrap = func(v string) string { return et + "(" + v + ")" }
		}
		if f.Op.Kind == ast.Constant {
			if !hasInit {
				return "", fmt.Errorf("field %q: constant without a value", f.Name)
			}
			return render("fieldConstant", struct {
				Field, Assign       string
				Optional, UsePMAP64 bool
			}{Field: fname, Assign: wrap(initExpr), Optional: optional, UsePMAP64: pmMode == pmapUint64})
		}
		var slot string
		if opUsesSlot(f.Op.Kind) {
			slot = g.addSlot(slotPrefix+fname, f)
		}
		if pmMode != pmapFull {
			return emitInlineUint(f.Op.Kind, f.Type, optional, hasInit, initExpr, slot, func(v string) string {
				if optional {
					return fmt.Sprintf("m.%s = %s\nm.Has%s = true", fname, wrap(v), fname)
				}
				return fmt.Sprintf("m.%s = %s", fname, wrap(v))
			}), nil
		}
		call, popPMAP := uintDecodeCall(f.Op.Kind, f.Type, optional, hasInit, initExpr, slot, pmMode)
		return render("fieldUint", struct {
			Field, Call, Assign string
			Optional, PopPMAP   bool
		}{Field: fname, Call: call, Assign: wrap("v"), Optional: optional, PopPMAP: popPMAP})

	case ast.Decimal:
		if f.Op.Kind == ast.Constant {
			hasInit, m, e, err := decimalInitial(f)
			if err != nil {
				return "", err
			}
			if !hasInit {
				return "", fmt.Errorf("field %q: constant without a value", f.Name)
			}
			return render("fieldConstant", struct {
				Field, Assign       string
				Optional, UsePMAP64 bool
			}{Field: fname, Assign: fmt.Sprintf("fastcore.Decimal{Mant: %s, Exp: %s}", m, e), Optional: optional, UsePMAP64: pmMode == pmapUint64})
		}
		if f.Exponent != nil || f.Mantissa != nil {
			return g.decimalIndividualStep(slotPrefix, f, optional, pmMode)
		}
		hasInit, m, e, err := decimalInitial(f)
		if err != nil {
			return "", err
		}
		if pmMode != pmapFull {
			switch f.Op.Kind {
			case ast.NoOp:
				return emitInlineDecimalNone(fname, optional), nil
			case ast.Default:
				return emitInlineDecimalDefault(fname, optional, hasInit, m, e), nil
			case ast.Delta:
				slot := g.addSlot(slotPrefix+fname, f)
				return emitInlineDecimalDelta(fname, optional, hasInit, m, e, slot), nil
			}
		}
		var slotExpr string
		if opUsesSlot(f.Op.Kind) {
			slot := g.addSlot(slotPrefix+fname, f)
			slotExpr = "&d." + slot
		} else {
			slotExpr = "nil"
		}
		if f.Op.Kind == ast.Delta {
			return render("fieldDecimalDelta", struct {
				Field, Mant, Exp, Slot string
				Optional, HasInit      bool
			}{Field: fname, Mant: m, Exp: e, Slot: strings.TrimPrefix(slotExpr, "&d."), Optional: optional, HasInit: hasInit})
		}
		op, _ := operatorExpr(f.Op.Kind)
		usesBit := opUsesPMAPBit(f.Op.Kind, optional)
		var call string
		var popPMAP bool
		if pmMode == pmapFull {
			call = fmt.Sprintf("fastcore.DecodeDecimal(r, pm, %s, %t, %t, fastcore.Decimal{Mant: %s, Exp: %s}, %s)", op, optional, hasInit, m, e, slotExpr)
		} else {
			bitArg := "false"
			if usesBit {
				bitArg = "pmBit"
				popPMAP = true
			}
			call = fmt.Sprintf("fastcore.DecodeDecimalBit(r, %s, %s, %t, %t, fastcore.Decimal{Mant: %s, Exp: %s}, %s)", bitArg, op, optional, hasInit, m, e, slotExpr)
		}
		return render("fieldDecimal", struct {
			Field, Call       string
			Optional, PopPMAP bool
		}{Field: fname, Call: call, Optional: optional, PopPMAP: popPMAP})

	case ast.ASCIIString, ast.UnicodeString, ast.ByteVector:
		return g.bytesFieldStep(slotPrefix, f, optional, pmMode)

	case ast.BitGroup:
		return g.bitGroupStep(slotPrefix, f)
	}
	return "", fmt.Errorf("field %q: type not yet supported by emitter", f.Name)
}

// decimalIndividualStep renders a decimal whose exponent and mantissa carry
// separate operators (§6.2.2). They decode as two integer fields: the exponent
// is int32 and optional iff the decimal is optional; the mantissa is int64 and
// mandatory, present only when the exponent is present (§10.5.1).
func (g *generator) decimalIndividualStep(slotPrefix string, f *ast.Field, optional bool, pmMode int) (string, error) {
	fname := exported(f.Name)
	expOp, expHas, expInit := opIntParts(f.Exponent)
	mantOp, mantHas, mantInit := opIntParts(f.Mantissa)
	var expSlot, mantSlot string
	if opUsesSlot(expOp) {
		expSlot = g.addSlot(slotPrefix+fname+"Exp", &ast.Field{Type: ast.Int32})
	}
	if opUsesSlot(mantOp) {
		mantSlot = g.addSlot(slotPrefix+fname+"Mant", &ast.Field{Type: ast.Int64})
	}
	if pmMode != pmapFull {
		return emitInlineDecimalIndividual(fname, optional, expOp, expHas, expInit, expSlot, mantOp, mantHas, mantInit, mantSlot), nil
	}
	expCall, expPop := intDecodeCall(expOp, "fastcore.W32", optional, expHas, expInit, expSlot, pmMode)
	mantCall, mantPop := intDecodeCall(mantOp, "fastcore.W64", false, mantHas, mantInit, mantSlot, pmMode)
	return render("fieldDecimalIndividual", struct {
		Field, ExpCall, MantCall          string
		Optional, ExpPopPMAP, MantPopPMAP bool
	}{
		Field:       fname,
		ExpCall:     expCall,
		MantCall:    mantCall,
		Optional:    optional,
		ExpPopPMAP:  expPop,
		MantPopPMAP: mantPop,
	})
}

// opIntParts returns the operator kind, has-initial flag, and integer initial
// expression for an optional decimal component operator (nil = none).
func opIntParts(op *ast.Op) (kind ast.OpKind, hasInit bool, initExpr string) {
	if op == nil {
		return ast.NoOp, false, "0"
	}
	if !op.HasInitial {
		return op.Kind, false, "0"
	}
	n, err := strconv.ParseInt(strings.TrimSpace(op.Initial), 10, 64)
	if err != nil {
		return op.Kind, false, "0"
	}
	return op.Kind, true, strconv.FormatInt(n, 10)
}

// bitGroupStep renders the decode for a bit group: read the SBIT entity, then
// unpack each fixed-width sub-field. Only mandatory sub-fields and a bit group
// without an operator are supported for now.
func (g *generator) bitGroupStep(slotPrefix string, f *ast.Field) (string, error) {
	if f.Op.Kind != ast.NoOp {
		return "", fmt.Errorf("field %q: bitGroup with an operator not yet supported", f.Name)
	}

	widths := make([]int, len(f.BitFields))
	totalW := 0
	for i, bf := range f.BitFields {
		if bf.Presence == ast.Optional {
			return "", fmt.Errorf("field %q: optional bit-group sub-field %q not yet supported", f.Name, bf.Name)
		}
		w := bitFieldWidth(bf)
		if w <= 0 {
			return "", fmt.Errorf("field %q: cannot determine bit width of sub-field %q", f.Name, bf.Name)
		}
		widths[i] = w
		totalW += w
	}

	if totalW <= 63 {
		lines := make([]string, 0, len(f.BitFields))
		off := 0
		for i, bf := range f.BitFields {
			w := widths[i]
			field := exported(bf.Name)
			switch bf.Type {
			case ast.Int32, ast.Int64:
				if off == 0 {
					lines = append(lines, fmt.Sprintf("\t\tm.%s = int64(bgBits) >> %d", field, 64-w))
				} else {
					lines = append(lines, fmt.Sprintf("\t\tm.%s = int64(bgBits<<%d) >> %d", field, off, 64-w))
				}
			case ast.Boolean:
				lines = append(lines, fmt.Sprintf("\t\tm.%s = (bgBits>>%d)&1 != 0", field, 64-off-1))
			default: // UInt32/UInt64/Enum/Set
				shift := 64 - off - w
				mask := (uint64(1) << w) - 1
				if off == 0 {
					lines = append(lines, fmt.Sprintf("\t\tm.%s = bgBits >> %d", field, shift))
				} else {
					lines = append(lines, fmt.Sprintf("\t\tm.%s = (bgBits >> %d) & 0x%x", field, shift, mask))
				}
			}
			off += w
		}
		return render("bitgroup64", struct {
			TotalWidth int
			Fields     []string
		}{TotalWidth: totalW, Fields: lines})
	}

	buf := "bg_" + sanitize(slotPrefix+exported(f.Name))
	g.pmaps = append(g.pmaps, buf)

	lines := make([]string, 0, len(f.BitFields))
	for i, bf := range f.BitFields {
		w := widths[i]
		var tmpl string
		switch bf.Type {
		case ast.Int32, ast.Int64:
			tmpl = "bitfieldInt"
		case ast.Boolean:
			tmpl = "bitfieldBool"
		default: // UInt32/UInt64/Enum/Set
			tmpl = "bitfieldUint"
		}
		line, err := render(tmpl, struct {
			Field string
			Width int
		}{Field: exported(bf.Name), Width: w})
		if err != nil {
			return "", err
		}
		lines = append(lines, line)
	}
	return render("bitgroup", struct {
		Buf    string
		Fields []string
	}{Buf: buf, Fields: lines})
}

// bitFieldWidth returns the number of bits a bit-group sub-field occupies: the
// explicit width for int2..int7 / uInt1..uInt7, or a derived width for enum
// (ceil(log2(n))), set (n), and boolean (1) — all mandatory (§FAST 1.2 Bit Group).
func bitFieldWidth(f *ast.Field) int {
	if f.BitWidth > 0 {
		return f.BitWidth
	}
	switch f.Type {
	case ast.Boolean:
		return 1
	case ast.Enum:
		return bitsForCount(len(f.Elements))
	case ast.Set:
		return len(f.Elements)
	}
	return 0
}

// bitsForCount returns ceil(log2(n)), with a minimum of 1.
func bitsForCount(n int) int {
	w := 1
	for (1 << w) < n {
		w++
	}
	return w
}

func (g *generator) bytesFieldStep(slotPrefix string, f *ast.Field, optional bool, pmMode int) (string, error) {
	fname := exported(f.Name)
	if f.Op.Kind == ast.Constant && f.Type != ast.ByteVector {
		if !f.Op.HasInitial {
			return "", fmt.Errorf("field %q: constant without a value", f.Name)
		}
		assign := strconv.Quote(f.Op.Initial)
		if g.opts.StringBytes {
			assign = fmt.Sprintf("append(m.%s[:0], %s...)", fname, strconv.Quote(f.Op.Initial))
		}
		return render("fieldConstant", struct {
			Field, Assign       string
			Optional, UsePMAP64 bool
		}{Field: fname, Assign: assign, Optional: optional, UsePMAP64: pmMode == pmapUint64})
	}
	if f.Op.Kind == ast.NoOp && pmMode != pmapFull {
		return emitInlineBytesNone(fname, f.Type, optional, g.opts.StringBytes), nil
	}
	var slotExpr string
	if opUsesSlot(f.Op.Kind) {
		slot := g.addSlot(slotPrefix+fname, f)
		slotExpr = "&d." + slot
	} else {
		slotExpr = "nil"
	}
	assign := "string(v)"
	if f.Type == ast.ByteVector {
		assign = "v"
	} else if g.opts.StringBytes {
		assign = fmt.Sprintf("append(m.%s[:0], v...)", fname)
	}
	initExpr := bytesInitial(f)

	switch f.Op.Kind {
	case ast.Delta:
		fn := "DecodeASCIIDelta"
		if f.Type != ast.ASCIIString {
			fn = "DecodeUnicodeDelta"
		}
		return render("fieldBytesDelta", struct {
			Field, Fn, Init, Slot, Assign string
			Optional, HasInit             bool
		}{Field: fname, Fn: fn, Init: initExpr, Slot: strings.TrimPrefix(slotExpr, "&d."), Assign: assign, Optional: optional, HasInit: f.Op.HasInitial})
	case ast.Tail:
		if f.Type != ast.ASCIIString {
			return "", fmt.Errorf("field %q: tail on non-ascii not yet supported", f.Name)
		}
		var call string
		var popPMAP bool
		if pmMode == pmapFull {
			call = fmt.Sprintf("fastcore.DecodeASCIITail(r, pm, %t, %t, %s, %s)", optional, f.Op.HasInitial, initExpr, slotExpr)
		} else {
			call = fmt.Sprintf("fastcore.DecodeASCIITailBit(r, pmBit, %t, %t, %s, %s)", optional, f.Op.HasInitial, initExpr, slotExpr)
			popPMAP = true
		}
		return render("fieldBytesTail", struct {
			Field, Call, Assign string
			Optional, PopPMAP   bool
		}{Field: fname, Call: call, Assign: assign, Optional: optional, PopPMAP: popPMAP})
	default:
		op, _ := operatorExpr(f.Op.Kind)
		kind := "fastcore.ASCIIKind"
		if f.Type != ast.ASCIIString {
			kind = "fastcore.ByteVectorKind"
		}
		usesBit := opUsesPMAPBit(f.Op.Kind, optional)
		var call string
		var popPMAP bool
		if pmMode == pmapFull {
			call = fmt.Sprintf("fastcore.DecodeBytes(r, pm, %s, %s, %t, %t, %s, %s)", op, kind, optional, f.Op.HasInitial, initExpr, slotExpr)
		} else {
			bitArg := "false"
			if usesBit {
				bitArg = "pmBit"
				popPMAP = true
			}
			call = fmt.Sprintf("fastcore.DecodeBytesBit(r, %s, %s, %s, %t, %t, %s, %s)", bitArg, op, kind, optional, f.Op.HasInitial, initExpr, slotExpr)
		}
		return render("fieldBytes", struct {
			Field, Call, Assign string
			Optional, PopPMAP   bool
		}{Field: fname, Call: call, Assign: assign, Optional: optional, PopPMAP: popPMAP})
	}
}

// render executes a named template into a string.
func render(name string, data any) (string, error) {
	var b strings.Builder
	if err := codeTemplates.ExecuteTemplate(&b, name, data); err != nil {
		return "", err
	}
	return b.String(), nil
}

// addSlot records a dictionary slot for a field and returns its decoder field name.
func (g *generator) addSlot(path string, f *ast.Field) string {
	name := "s_" + sanitize(path)
	g.slots = append(g.slots, slotDecl{Name: name, Type: slotType(f)})
	return name
}

// --- type / initial-value mapping helpers ---

// enumTypeName returns the Go type name for an enum/set field and registers the
// type for emission (deduped by name). A field resolved from a named <define>
// shares one type across templates; an anonymous enum gets a per-field type
// named after the struct and field.
func (g *generator) enumTypeName(f *ast.Field, structName string) string {
	var name string
	if f.TypeName != "" {
		name = exported(f.TypeName)
	} else {
		name = structName + exported(f.Name)
	}
	if !g.enumSeen[name] {
		g.enumSeen[name] = true
		g.enums = append(g.enums, enumType{Name: name, Elements: f.Elements})
	}
	return name
}

// goFieldType is goType but resolves enum/set fields to their generated named
// type (registering it) and applies generator options like StringBytes.
func (g *generator) goFieldType(f *ast.Field, structName string) (string, error) {
	if f.Type == ast.Enum || f.Type == ast.Set {
		return g.enumTypeName(f, structName), nil
	}
	if g.opts.StringBytes && (f.Type == ast.ASCIIString || f.Type == ast.UnicodeString) {
		return "[]byte", nil
	}
	return goType(f)
}

func goType(f *ast.Field) (string, error) {
	switch f.Type {
	case ast.Int32, ast.Int64:
		return "int64", nil
	case ast.UInt32, ast.UInt64, ast.Enum, ast.Set:
		return "uint64", nil
	case ast.Boolean:
		return "bool", nil
	case ast.Decimal:
		return "fastcore.Decimal", nil
	case ast.ASCIIString, ast.UnicodeString:
		return "string", nil
	case ast.ByteVector:
		return "[]byte", nil
	case ast.Timestamp:
		return "time.Time", nil
	case ast.BitGroup:
		return "", fmt.Errorf("field %q: bitGroup not yet supported by emitter", f.Name)
	}
	return "", fmt.Errorf("field %q: unknown type", f.Name)
}

func slotType(f *ast.Field) string {
	switch f.Type {
	case ast.Int32, ast.Int64, ast.Timestamp:
		return "fastcore.IntSlot"
	case ast.UInt32, ast.UInt64, ast.Enum, ast.Set, ast.Boolean:
		return "fastcore.UintSlot"
	case ast.Decimal:
		return "fastcore.DecimalSlot"
	default:
		return "fastcore.BytesSlot"
	}
}

func operatorExpr(k ast.OpKind) (string, bool) {
	switch k {
	case ast.Constant:
		return "fastcore.OpConstant", true
	case ast.Default:
		return "fastcore.OpDefault", true
	case ast.Copy:
		return "fastcore.OpCopy", true
	case ast.Increment:
		return "fastcore.OpIncrement", true
	case ast.Delta:
		return "fastcore.OpDelta", true
	case ast.Tail:
		return "fastcore.OpTail", true
	default:
		return "fastcore.OpNone", false
	}
}

func uintDecodeCall(op ast.OpKind, typ ast.BaseType, optional, hasInitial bool, initial, slot string, pmMode int) (string, bool) {
	opt := strconv.FormatBool(optional)
	init := strconv.FormatBool(hasInitial)
	switch op {
	case ast.Constant:
		if pmMode == pmapFull {
			return fmt.Sprintf("fastcore.DecodeUintConstant(pm, %s, %s)", opt, initial), false
		}
		return fmt.Sprintf("fastcore.DecodeUintConstant(nil, %s, %s)", opt, initial), false
	case ast.Default:
		if pmMode == pmapFull {
			return fmt.Sprintf("fastcore.DecodeUintDefault(r, pm, %s, %s, %s)", opt, init, initial), false
		}
		return fmt.Sprintf("fastcore.DecodeUintDefaultBit(r, pmBit, %s, %s, %s)", opt, init, initial), true
	case ast.Copy:
		if pmMode == pmapFull {
			return fmt.Sprintf("fastcore.DecodeUintCopy(r, pm, %s, %s, %s, &d.%s)", opt, init, initial, slot), false
		}
		return fmt.Sprintf("fastcore.DecodeUintCopyBit(r, pmBit, %s, %s, %s, &d.%s)", opt, init, initial, slot), true
	case ast.Increment:
		if pmMode == pmapFull {
			return fmt.Sprintf("fastcore.DecodeUintIncrement(r, pm, %s, %s, %s, %s, &d.%s)", widthExpr(typ), opt, init, initial, slot), false
		}
		return fmt.Sprintf("fastcore.DecodeUintIncrementBit(r, pmBit, %s, %s, %s, %s, &d.%s)", widthExpr(typ), opt, init, initial, slot), true
	case ast.Delta:
		return fmt.Sprintf("fastcore.DecodeUintDelta(r, %s, %s, %s, &d.%s)", opt, init, initial, slot), false
	default:
		return fmt.Sprintf("fastcore.DecodeUintNone(r, %s)", opt), false
	}
}

// intDecodeCall mirrors uintDecodeCall for signed fields, emitting a direct
// per-operator call instead of the DecodeInt dispatcher.
func intDecodeCall(op ast.OpKind, width string, optional, hasInitial bool, initial, slot string, pmMode int) (string, bool) {
	opt := strconv.FormatBool(optional)
	init := strconv.FormatBool(hasInitial)
	switch op {
	case ast.Constant:
		if pmMode == pmapFull {
			return fmt.Sprintf("fastcore.DecodeIntConstant(pm, %s, %s)", opt, initial), false
		}
		return fmt.Sprintf("fastcore.DecodeIntConstant(nil, %s, %s)", opt, initial), false
	case ast.Default:
		if pmMode == pmapFull {
			return fmt.Sprintf("fastcore.DecodeIntDefault(r, pm, %s, %s, %s)", opt, init, initial), false
		}
		return fmt.Sprintf("fastcore.DecodeIntDefaultBit(r, pmBit, %s, %s, %s)", opt, init, initial), true
	case ast.Copy:
		if pmMode == pmapFull {
			return fmt.Sprintf("fastcore.DecodeIntCopy(r, pm, %s, %s, %s, &d.%s)", opt, init, initial, slot), false
		}
		return fmt.Sprintf("fastcore.DecodeIntCopyBit(r, pmBit, %s, %s, %s, &d.%s)", opt, init, initial, slot), true
	case ast.Increment:
		if pmMode == pmapFull {
			return fmt.Sprintf("fastcore.DecodeIntIncrement(r, pm, %s, %s, %s, %s, &d.%s)", width, opt, init, initial, slot), false
		}
		return fmt.Sprintf("fastcore.DecodeIntIncrementBit(r, pmBit, %s, %s, %s, %s, &d.%s)", width, opt, init, initial, slot), true
	case ast.Delta:
		return fmt.Sprintf("fastcore.DecodeIntDelta(r, %s, %s, %s, &d.%s)", opt, init, initial, slot), false
	default:
		return fmt.Sprintf("fastcore.DecodeIntNone(r, %s)", opt), false
	}
}

// widthExpr returns the fastcore.IntWidth for a field type, so the generated
// increment wraps at the right boundary (int32/uInt32 are 32-bit).
func widthExpr(t ast.BaseType) string {
	if t == ast.Int32 || t == ast.UInt32 {
		return "fastcore.W32"
	}
	return "fastcore.W64"
}

func unitExpr(unit string) string {
	switch unit {
	case "day":
		return "fastcore.UnitDay"
	case "second":
		return "fastcore.UnitSecond"
	case "microsecond":
		return "fastcore.UnitMicrosecond"
	case "nanosecond":
		return "fastcore.UnitNanosecond"
	default:
		return "fastcore.UnitMillisecond"
	}
}

func intInitial(f *ast.Field) (bool, string, error) {
	if !f.Op.HasInitial {
		return false, "0", nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(f.Op.Initial), 10, 64)
	if err != nil {
		return false, "0", fmt.Errorf("field %q: bad integer initial %q: %w", f.Name, f.Op.Initial, err)
	}
	return true, strconv.FormatInt(n, 10), nil
}

func uintInitial(f *ast.Field) (bool, string, error) {
	if !f.Op.HasInitial {
		return false, "0", nil
	}
	s := strings.TrimSpace(f.Op.Initial)
	if f.Type == ast.Boolean {
		if s == "true" {
			return true, "1", nil
		}
		return true, "0", nil
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return false, "0", fmt.Errorf("field %q: bad unsigned initial %q: %w", f.Name, f.Op.Initial, err)
	}
	return true, strconv.FormatUint(n, 10), nil
}

func decimalInitial(f *ast.Field) (has bool, mant, exp string, err error) {
	if !f.Op.HasInitial {
		return false, "0", "0", nil
	}
	m, e, err := parseDecimal(strings.TrimSpace(f.Op.Initial))
	if err != nil {
		return false, "0", "0", fmt.Errorf("field %q: %w", f.Name, err)
	}
	return true, strconv.FormatInt(m, 10), strconv.FormatInt(int64(e), 10), nil
}

// parseDecimal converts a decimal literal to a normalized mantissa/exponent
// (§6.3.2: drop trailing zero digits so mant % 10 != 0).
func parseDecimal(s string) (mant int64, exp int32, err error) {
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(strings.TrimPrefix(s, "+"), "-")
	intPart, fracPart, _ := strings.Cut(s, ".")
	digits := intPart + fracPart
	if digits == "" {
		return 0, 0, fmt.Errorf("bad decimal %q", s)
	}
	m, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("bad decimal %q: %w", s, err)
	}
	exp = -int32(len(fracPart))
	for m != 0 && m%10 == 0 {
		m /= 10
		exp++
	}
	if neg {
		m = -m
	}
	return m, exp, nil
}

func bytesInitial(f *ast.Field) string {
	if !f.Op.HasInitial {
		return "nil"
	}
	return "[]byte(" + strconv.Quote(f.Op.Initial) + ")"
}

// --- identifier helpers ---

func exported(name string) string {
	var b strings.Builder
	upper := true
	for _, r := range name {
		if r == '_' || r == '-' || r == ' ' || r == '.' {
			upper = true
			continue
		}
		if upper {
			b.WriteRune(toUpper(r))
			upper = false
		} else {
			b.WriteRune(r)
		}
	}
	s := b.String()
	if s == "" {
		return "X"
	}
	if c := s[0]; c >= '0' && c <= '9' {
		return "X" + s
	}
	return s
}

func sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func toUpper(r rune) rune {
	if r >= 'a' && r <= 'z' {
		return r - 32
	}
	return r
}
