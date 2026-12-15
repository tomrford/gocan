package odx

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tomrford/gocan/internal/xmldoc"
)

type comParamBinding struct {
	idRef    string
	protocol string
	param    ComParam
}

func (eff *effectiveLayer) mergeComParams(idx *docIndex, target *rawLayer, db *Database) []comParamBinding {
	return eff.mergeComParamsRec(idx, target, make(map[*rawLayer]bool), db)
}

func (eff *effectiveLayer) mergeComParamsRec(
	idx *docIndex,
	layer *rawLayer,
	active map[*rawLayer]bool,
	db *Database,
) []comParamBinding {
	if active[layer] {
		return nil
	}
	active[layer] = true
	defer delete(active, layer)

	type cpKey struct {
		idRef    string
		protocol string
	}
	order := make([]cpKey, 0)
	byKey := make(map[cpKey]comParamBinding)

	// Inherit from parents in ascending priority order (lower priority first,
	// higher priority overwrites).
	for _, binding := range eff.parentBindings(idx, layer, active) {
		for _, cp := range eff.mergeComParamsRec(idx, binding.layer, active, db) {
			key := cpKey{idRef: cp.idRef, protocol: cp.protocol}
			if _, exists := byKey[key]; !exists {
				order = append(order, key)
			}
			byKey[key] = cp
		}
	}

	// Local COMPARAM-REFS override inherited ones with the same (ID-REF, protocol).
	for _, refNode := range layer.node.Child("COMPARAM-REFS").ChildrenNamed("COMPARAM-REF") {
		cp, ok := resolveComParamRef(idx, layer, eff.importedByLayer[layer], refNode, db)
		if !ok {
			continue
		}
		key := cpKey{idRef: cp.idRef, protocol: cp.protocol}
		if _, exists := byKey[key]; !exists {
			order = append(order, key)
		}
		byKey[key] = cp
	}

	out := make([]comParamBinding, 0, len(order))
	for _, key := range order {
		out = append(out, byKey[key])
	}
	return out
}

func resolveComParamRef(
	idx *docIndex,
	layer *rawLayer,
	imports []*rawLayer,
	refNode *xmldoc.Element,
	db *Database,
) (comParamBinding, bool) {
	idRef := refNode.Attr("ID-REF")
	protocol := refNode.Child("PROTOCOL-SNREF").Attr("SHORT-NAME")

	entry, err := idx.resolveRef(refNode, layer.fragments, imports)
	if err != nil {
		db.report(layer.info.ShortName+"/COMPARAM-REFS", Metadata{ID: idRef}, DiagnosticComParam, sourceError(layer.source, err))
		return comParamBinding{}, false
	}

	def := entry.node
	meta := extractMetadata(def)
	cp := ComParam{
		Metadata:   meta,
		Protocol:   protocol,
		ParamClass: def.Attr("PARAM-CLASS"),
	}

	switch def.Name {
	case "COMPARAM":
		if sv := refNode.Child("SIMPLE-VALUE"); sv != nil {
			cp.Value = sv.Text()
		} else {
			cp.Value = def.ChildText("PHYSICAL-DEFAULT-VALUE")
		}
	case "COMPLEX-COMPARAM":
		cv := refNode.Child("COMPLEX-VALUE")
		if cv == nil {
			if defaults := def.Child("COMPLEX-PHYSICAL-DEFAULT-VALUE"); defaults != nil {
				if cvs := defaults.Child("COMPLEX-VALUES"); cvs != nil {
					cv = cvs.Child("COMPLEX-VALUE")
				}
			}
		}
		cp.Values = make(map[string]string)
		extractComplexComParamValues(def, cv, cp.Values, &cp.RawValues)
	default:
		db.report(layer.info.ShortName+"/COMPARAM-REFS", meta, DiagnosticComParam,
			sourceError(layer.source, invalidf("COMPARAM-REF %q points to %s", idRef, def.Name)))
		return comParamBinding{}, false
	}

	return comParamBinding{idRef: idRef, protocol: protocol, param: cp}, true
}

func extractComplexComParamValues(def, cv *xmldoc.Element, named map[string]string, raw *[]string) {
	// Collect child COMPARAM / COMPLEX-COMPARAM definitions in positional order.
	var defs []*xmldoc.Element
	for _, child := range def.Children {
		if child.Name == "COMPARAM" || child.Name == "COMPLEX-COMPARAM" {
			defs = append(defs, child)
		}
	}
	var valNodes []*xmldoc.Element
	if cv != nil {
		for _, child := range cv.Children {
			if child.Name == "SIMPLE-VALUE" || child.Name == "COMPLEX-VALUE" {
				valNodes = append(valNodes, child)
			}
		}
	}
	for i, childDef := range defs {
		var valNode *xmldoc.Element
		if i < len(valNodes) {
			valNode = valNodes[i]
		}
		if childDef.Name == "COMPLEX-COMPARAM" {
			extractComplexComParamValues(childDef, valNode, named, raw)
			continue
		}
		sn := childDef.ChildText("SHORT-NAME")
		val := ""
		if valNode != nil && valNode.Name == "SIMPLE-VALUE" {
			val = valNode.Text()
		} else {
			val = childDef.ChildText("PHYSICAL-DEFAULT-VALUE")
		}
		*raw = append(*raw, val)
		if sn != "" {
			named[sn] = val
		}
	}
}

func populateComParams(eff *effectiveLayer, db *Database) {
	db.comParamsByName = make(map[string]int, len(eff.comParamRefs))
	for _, b := range eff.comParamRefs {
		idx := len(db.ComParams)
		db.ComParams = append(db.ComParams, b.param)
		sn := b.param.ShortName
		if sn == "" {
			continue
		}
		if prevIdx, exists := db.comParamsByName[sn]; !exists {
			db.comParamsByName[sn] = idx
		} else if prevIdx < 0 {
			// Already ambiguous across protocols.
		} else {
			prev := db.ComParams[prevIdx]
			switch {
			case prev.Protocol != "" && b.param.Protocol != "" && prev.Protocol != b.param.Protocol:
				// Different protocols both define this short name; keep ambiguous
				// for protocol-unscoped Database.ComParam lookup.
				db.comParamsByName[sn] = -1
			case b.param.Protocol != "" || prev.Protocol == "":
				db.comParamsByName[sn] = idx
			}
		}
	}
	db.CAN = extractDefaultCANConfig(db)
}

var txDLPattern = regexp.MustCompile(`TX_DL\s*=\s*([0-9]+)`)

// canComParamNames are the ComParam short names that populate CANConfig.
func isCANComParam(name string) bool {
	switch name {
	case "CP_CanPhysReqId", "CP_CanRespUSDTId", "CP_CanFuncReqId",
		"CP_Baudrate", "CP_CANFDBaudrate", "CP_CANFDTxMaxDataLength",
		"CP_P2Max", "CP_P2Star", "CP_S3Client", "CP_UniqueRespIdTable":
		return true
	default:
		return false
	}
}

func extractDefaultCANConfig(db *Database) CANConfig {
	protocols := make(map[string]struct{})
	var onlyProto string
	for _, cp := range db.ComParams {
		if !isCANComParam(cp.ShortName) || cp.Protocol == "" {
			continue
		}
		if _, seen := protocols[cp.Protocol]; !seen {
			protocols[cp.Protocol] = struct{}{}
			onlyProto = cp.Protocol
		}
	}
	if len(protocols) > 1 {
		names := make([]string, 0, len(protocols))
		for p := range protocols {
			names = append(names, p)
		}
		sort.Strings(names)
		db.report(db.Layer.ShortName+"/COMPARAM", db.Layer.Metadata, DiagnosticComParam,
			fmt.Errorf("multiple protocols (%s) define CAN communication parameters; use CANForProtocol to select one", strings.Join(names, ", ")))
		return CANConfig{}
	}
	return extractCANConfigForProtocol(db, onlyProto, true)
}

// CANForProtocol resolves CANConfig for one specific protocol short name,
// falling back to protocol-agnostic ComParams when a parameter is not set for
// that protocol.
func (db *Database) CANForProtocol(protocol string) CANConfig {
	if db == nil {
		return CANConfig{}
	}
	return extractCANConfigForProtocol(db, protocol, false)
}

func extractCANConfigForProtocol(db *Database, protocol string, reportErrors bool) CANConfig {
	var cfg CANConfig

	lookupComParam := func(name string) (ComParam, bool) {
		var fallback *ComParam
		var matched *ComParam
		for i := range db.ComParams {
			cp := &db.ComParams[i]
			if cp.ShortName != name {
				continue
			}
			if protocol != "" && cp.Protocol == protocol {
				matched = cp
			} else if cp.Protocol == "" {
				fallback = cp
			}
		}
		if matched != nil {
			return *matched, true
		}
		if fallback != nil {
			return *fallback, true
		}
		return ComParam{}, false
	}

	// Helper to find either a standalone ComParam or a sub-value inside
	// CP_UniqueRespIdTable (as defined by ISO 15765-2) within the selected
	// protocol scope.
	lookupValue := func(name string) (string, bool) {
		if cp, ok := lookupComParam(name); ok && cp.Value != "" {
			return cp.Value, true
		}
		if table, ok := lookupComParam("CP_UniqueRespIdTable"); ok {
			if v, ok := table.Values[name]; ok && v != "" {
				return v, true
			}
		}
		return "", false
	}

	parseU32 := func(name string) *uint32 {
		raw, ok := lookupValue(name)
		if !ok {
			return nil
		}
		v, err := strconv.ParseUint(strings.TrimSpace(raw), 0, 32)
		if err != nil {
			if reportErrors {
				db.report(db.Layer.ShortName+"/COMPARAM/"+name, Metadata{ShortName: name}, DiagnosticComParam,
					fmt.Errorf("invalid unsigned integer ComParam %s=%q", name, raw))
			}
			return nil
		}
		u := uint32(v)
		return &u
	}

	parseMicros := func(name string) *time.Duration {
		raw, ok := lookupValue(name)
		if !ok {
			return nil
		}
		v, err := strconv.ParseUint(strings.TrimSpace(raw), 0, 64)
		if err != nil {
			if reportErrors {
				db.report(db.Layer.ShortName+"/COMPARAM/"+name, Metadata{ShortName: name}, DiagnosticComParam,
					fmt.Errorf("invalid duration ComParam %s=%q", name, raw))
			}
			return nil
		}
		d := time.Duration(v) * time.Microsecond
		return &d
	}

	cfg.PhysRequestID = parseU32("CP_CanPhysReqId")
	cfg.PhysResponseID = parseU32("CP_CanRespUSDTId")
	cfg.FuncRequestID = parseU32("CP_CanFuncReqId")
	cfg.Baudrate = parseU32("CP_Baudrate")
	cfg.DataBaudrate = parseU32("CP_CANFDBaudrate")
	cfg.P2Max = parseMicros("CP_P2Max")
	cfg.P2StarMax = parseMicros("CP_P2Star")
	cfg.S3Client = parseMicros("CP_S3Client")

	if raw, ok := lookupValue("CP_CANFDTxMaxDataLength"); ok {
		if strings.Contains(strings.ToUpper(raw), "CANFD") {
			cfg.CANFD = true
		}
		if m := txDLPattern.FindStringSubmatch(raw); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
				cfg.MaxPayloadSize = &n
			}
		}
	} else if cfg.DataBaudrate != nil {
		cfg.CANFD = true
	}

	return cfg
}
