package gopdf

// Optional content.
//
// A PDF can carry layers that are switched off: a draft stamp kept for
// later, a set of dimensions meant for one audience, a translation of
// the labels on a diagram. The document says which are off, and a
// renderer that ignores it does not merely miss a nicety — it paints
// things the author decided nobody should see, over the things they
// should.
//
// Two places say a layer is in play. Marked content brackets a run of
// operators with /OC ... BDC and EMC, and an XObject can carry an /OC of
// its own. Both are checked against the same set.

// hiddenLayers collects the optional-content groups the document's
// default configuration switches off.
//
// Groups are named by reference, because that is how content refers to
// them: a name in the resources leads to a group object, and it is the
// object that is on or off.
func hiddenLayers(r *Reader) map[int]bool {
	return hiddenLayersFor(r, "", "")
}

// hiddenLayersFor computes the set of hidden OCG object numbers under the named
// optional-content configuration (or /D when configName is empty) and applies
// any matching /AS usage application event ("View", "Print", "Export") per
// ISO 32000-1 §8.11.4.3–4.
func hiddenLayersFor(r *Reader, configName, event string) map[int]bool {
	props, ok := r.resolve(r.Catalog()["OCProperties"]).(Dict)
	if !ok {
		return nil
	}
	cfg, _ := r.resolve(props["D"]).(Dict)
	if configName != "" {
		for _, entry := range arrayOf(r, props["Configs"]) {
			if cd, ok := r.resolve(entry).(Dict); ok {
				if nm, ok := r.resolve(cd["Name"]).(String); ok && decodeTextString(nm) == configName {
					cfg = cd
					break
				}
			}
		}
	}
	if cfg == nil {
		return nil
	}
	off := make(map[int]bool)
	// /BaseState OFF turns everything off, and /ON then names the
	// exceptions. It is rare, and getting it backwards would hide the
	// whole document.
	if r.resolve(cfg["BaseState"]) == Name("OFF") {
		if all, ok := r.resolve(props["OCGs"]).(Array); ok {
			for _, e := range all {
				if ref, ok := e.(Ref); ok {
					off[ref.Num] = true
				}
			}
		}
		for _, e := range arrayOf(r, cfg["ON"]) {
			if ref, ok := e.(Ref); ok {
				delete(off, ref.Num)
			}
		}
	} else {
		for _, e := range arrayOf(r, cfg["OFF"]) {
			if ref, ok := e.(Ref); ok {
				off[ref.Num] = true
			}
		}
	}

	// ISO 32000-1 §8.11.4.4: apply /AS usage application dictionaries matching event.
	if event != "" {
		applyUsage := func(ref Ref, cats []string) {
			d, ok := r.resolve(ref).(Dict)
			if !ok {
				return
			}
			u := parseLayerUsage(r, d["Usage"])
			if u == nil {
				return
			}
			for _, cat := range cats {
				var state string
				switch cat {
				case "View":
					state = u.ViewState
				case "Print":
					state = u.PrintState
				case "Export":
					state = u.ExportState
				}
				if state == "OFF" {
					off[ref.Num] = true
				} else if state == "ON" {
					delete(off, ref.Num)
				}
			}
		}
		for _, entry := range arrayOf(r, cfg["AS"]) {
			ad, ok := r.resolve(entry).(Dict)
			if !ok {
				continue
			}
			ev, _ := r.resolve(ad["Event"]).(Name)
			if string(ev) != event {
				continue
			}
			var cats []string
			for _, c := range arrayOf(r, ad["Category"]) {
				if nm, ok := r.resolve(c).(Name); ok {
					cats = append(cats, string(nm))
				}
			}
			if len(cats) == 0 {
				continue
			}
			targets := arrayOf(r, ad["OCGs"])
			if len(targets) == 0 {
				targets = arrayOf(r, props["OCGs"])
			}
			for _, t := range targets {
				if ref, ok := t.(Ref); ok {
					applyUsage(ref, cats)
				}
			}
		}
	}

	if len(off) == 0 {
		return nil
	}
	return off
}

func arrayOf(r *Reader, v any) Array {
	a, _ := r.resolve(v).(Array)
	return a
}

// layerHidden reports whether an /OC entry names something switched off.
//
// The entry is either a group or a membership dictionary, which combines
// several groups under a policy (/P) or visibility expression (/VE, ISO
// 32000-1 §8.11.2.2.2). Membership dictionaries are always evaluated even
// when no groups are off, since /Not, /AllOff, and /AnyOff can hide content
// when referenced groups are on.
func (rn *renderer) layerHidden(v any) bool {
	if v == nil {
		return false
	}
	return rn.hiddenValue(v, 0)
}

func (rn *renderer) hiddenValue(v any, depth int) bool {
	if depth > 16 {
		return false
	}
	if ref, ok := v.(Ref); ok && rn.hidden[ref.Num] {
		return true
	}
	d, ok := rn.r.resolve(v).(Dict)
	if !ok {
		return false
	}
	if rn.r.resolve(d["Type"]) != Name("OCMD") {
		return false // a plain group, already checked by reference
	}
	// ISO 32000-1 §8.11.2.2.2: /VE takes precedence over /OCGs and /P.
	if ve := d["VE"]; ve != nil {
		return !rn.evalVisibilityExpr(ve, depth+1)
	}
	// A membership dictionary gathers groups under a policy.
	var groups []any
	switch t := d["OCGs"].(type) {
	case Ref:
		groups = []any{t}
	default:
		for _, e := range arrayOf(rn.r, d["OCGs"]) {
			groups = append(groups, e)
		}
	}
	if len(groups) == 0 {
		return false
	}
	on := 0
	for _, g := range groups {
		if !rn.hiddenValue(g, depth+1) {
			on++
		}
	}
	switch rn.r.resolve(d["P"]) {
	case Name("AllOn"):
		return on != len(groups)
	case Name("AnyOff"):
		return on == len(groups)
	case Name("AllOff"):
		return on != 0
	default: // AnyOn, and anything unrecognised
		return on == 0
	}
}

// evalVisibilityExpr evaluates an ISO 32000-1 §8.11.2.2.2 visibility
// expression array, returning true if the content should be visible.
func (rn *renderer) evalVisibilityExpr(v any, depth int) bool {
	if depth > 16 {
		return true
	}
	arr, ok := rn.r.resolve(v).(Array)
	if !ok || len(arr) < 2 {
		return true
	}
	op, ok := rn.r.resolve(arr[0]).(Name)
	if !ok {
		return true
	}
	evalOperand := func(elem any) bool {
		if _, isArr := rn.r.resolve(elem).(Array); isArr {
			return rn.evalVisibilityExpr(elem, depth+1)
		}
		if ref, isRef := elem.(Ref); isRef {
			return !rn.hidden[ref.Num]
		}
		return !rn.hiddenValue(elem, depth+1)
	}
	switch op {
	case "Not":
		return !evalOperand(arr[1])
	case "And":
		for _, elem := range arr[1:] {
			if !evalOperand(elem) {
				return false
			}
		}
		return true
	case "Or":
		for _, elem := range arr[1:] {
			if evalOperand(elem) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

// ocHidden resolves the operand of an /OC ... BDC against the resources,
// which is where a name is turned into the group or membership dictionary
// it stands for.
func (rn *renderer) ocHidden(res Dict, operand any) bool {
	name, ok := operand.(Name)
	if !ok {
		return rn.layerHidden(operand)
	}
	props, ok := rn.r.resolve(res["Properties"]).(Dict)
	if !ok {
		return false
	}
	return rn.layerHidden(props[name])
}
