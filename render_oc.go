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

const maxOCVisits = 1024

type ocEvalState struct {
	visits     int
	active     map[int]bool
	hiddenMemo map[int]bool
	veMemo     map[int]bool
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
	if rn.ocHiddenMemo == nil {
		rn.ocHiddenMemo = make(map[int]bool)
	}
	if rn.ocVEMemo == nil {
		rn.ocVEMemo = make(map[int]bool)
	}
	st := ocEvalState{
		active:     make(map[int]bool),
		hiddenMemo: rn.ocHiddenMemo,
		veMemo:     rn.ocVEMemo,
	}
	res, _ := rn.hiddenValue(v, 0, &st)
	return res
}

func (rn *renderer) hiddenValue(v any, depth int, st *ocEvalState) (bool, bool) {
	if depth > 16 || st.visits >= maxOCVisits {
		return false, false
	}
	st.visits++
	var refNum int
	hasRef := false
	if ref, ok := v.(Ref); ok {
		if rn.hidden[ref.Num] {
			return true, true
		}
		refNum, hasRef = ref.Num, true
		if res, cached := st.hiddenMemo[refNum]; cached {
			return res, true
		}
		if st.active[refNum] {
			return false, false
		}
		st.active[refNum] = true
		defer delete(st.active, refNum)
	}
	d, ok := rn.r.resolve(v).(Dict)
	if !ok {
		if hasRef {
			st.hiddenMemo[refNum] = false
		}
		return false, true
	}
	if rn.r.resolve(d["Type"]) != Name("OCMD") {
		if hasRef {
			st.hiddenMemo[refNum] = false
		}
		return false, true // a plain group, already checked by reference
	}
	// ISO 32000-1 §8.11.2.2.2: /VE takes precedence over /OCGs and /P.
	if ve := d["VE"]; ve != nil {
		vis, complete := rn.evalVisibilityExpr(ve, depth+1, st)
		res := !vis
		if hasRef && complete {
			st.hiddenMemo[refNum] = res
		}
		return res, complete
	}
	// A membership dictionary gathers groups under a policy.
	var groups []any
	switch t := d["OCGs"].(type) {
	case Ref:
		if arr, ok := rn.r.resolve(t).(Array); ok {
			groups = arr
		} else {
			groups = []any{t}
		}
	default:
		for _, e := range arrayOf(rn.r, d["OCGs"]) {
			groups = append(groups, e)
		}
	}
	if len(groups) == 0 {
		if hasRef {
			st.hiddenMemo[refNum] = false
		}
		return false, true
	}
	on := 0
	complete := true
	for _, g := range groups {
		if st.visits >= maxOCVisits {
			complete = false
			break
		}
		h, c := rn.hiddenValue(g, depth+1, st)
		if !c {
			complete = false
		}
		if !h {
			on++
		}
	}
	var res bool
	switch rn.r.resolve(d["P"]) {
	case Name("AllOn"):
		res = on != len(groups)
	case Name("AnyOff"):
		res = on == len(groups)
	case Name("AllOff"):
		res = on != 0
	default: // AnyOn, and anything unrecognised
		res = on == 0
	}
	if hasRef && complete {
		st.hiddenMemo[refNum] = res
	}
	return res, complete
}

// evalVisibilityExpr evaluates an ISO 32000-1 §8.11.2.2.2 visibility
// expression array, returning true if the content should be visible.
func (rn *renderer) evalVisibilityExpr(v any, depth int, st *ocEvalState) (bool, bool) {
	if depth > 16 || st.visits >= maxOCVisits {
		return true, false
	}
	st.visits++
	var refNum int
	hasRef := false
	if ref, ok := v.(Ref); ok {
		refNum, hasRef = ref.Num, true
		if res, cached := st.veMemo[refNum]; cached {
			return res, true
		}
		if st.active[refNum] {
			return true, false
		}
		st.active[refNum] = true
		defer delete(st.active, refNum)
	}
	arr, ok := rn.r.resolve(v).(Array)
	if !ok || len(arr) < 2 {
		if hasRef {
			st.veMemo[refNum] = true
		}
		return true, true
	}
	op, ok := rn.r.resolve(arr[0]).(Name)
	if !ok {
		if hasRef {
			st.veMemo[refNum] = true
		}
		return true, true
	}
	evalOperand := func(elem any) (bool, bool) {
		if st.visits >= maxOCVisits {
			return true, false
		}
		if _, isArr := rn.r.resolve(elem).(Array); isArr {
			return rn.evalVisibilityExpr(elem, depth+1, st)
		}
		if ref, isRef := elem.(Ref); isRef {
			st.visits++
			return !rn.hidden[ref.Num], true
		}
		h, c := rn.hiddenValue(elem, depth+1, st)
		return !h, c
	}
	var res bool
	complete := true
	switch op {
	case "Not":
		vis, c := evalOperand(arr[1])
		res, complete = !vis, c
	case "And":
		res = true
		for _, elem := range arr[1:] {
			if st.visits >= maxOCVisits {
				complete = false
				break
			}
			vis, c := evalOperand(elem)
			if !c {
				complete = false
			}
			if !vis {
				res = false
				break
			}
		}
	case "Or":
		res = false
		for _, elem := range arr[1:] {
			if st.visits >= maxOCVisits {
				complete = false
				break
			}
			vis, c := evalOperand(elem)
			if !c {
				complete = false
			}
			if vis {
				res = true
				break
			}
		}
	default:
		res = true
	}
	if hasRef && complete {
		st.veMemo[refNum] = res
	}
	return res, complete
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
