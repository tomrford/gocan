package odx

import (
	"fmt"
	"sort"

	"github.com/tomrford/gocan/internal/xmldoc"
)

type docFragment struct {
	docName string
	docType string
}

type indexedNode struct {
	source    string
	node      *xmldoc.Element
	layer     *rawLayer
	fragments []docFragment
}

type rawLayer struct {
	info      LayerInfo
	source    string
	node      *xmldoc.Element
	fragments []docFragment
}

type docIndex struct {
	// byFragment maps (docName, docType) -> ID -> *indexedNode (nil on duplicate ID in fragment).
	byFragment map[docFragment]map[string]*indexedNode
	// globalByID is a fallback lookup when a reference omits DOCREF/DOCTYPE and
	// resolves cleanly across a single fragment (or via container/layer scope).
	layers      []*rawLayer
	layersByID  map[string]*rawLayer // keyed by layer node pointer lookup via indexedNode
	comParams   []rawCategory        // COMPARAM-SUBSET or ODX 2.0 COMPARAM-SPEC
	comSpecs    []rawCategory        // ODX 2.2 COMPARAM-SPEC
	nodeToLayer map[*xmldoc.Element]*rawLayer
}

func layerPriority(kind LayerKind) int {
	// ASAM MCD-2D section 7.3.2.4: PROTOCOL < FUNCTIONAL-GROUP < BASE-VARIANT <
	// ECU-VARIANT, while ECU-SHARED-DATA overrides any other inherited parent
	// layer and is only overridden by local definitions on the child layer.
	switch kind {
	case LayerProtocol:
		return 1
	case LayerFunctionalGroup:
		return 2
	case LayerBaseVariant:
		return 3
	case LayerECUVariant:
		return 4
	case LayerECUSharedData:
		return 100
	default:
		return 0
	}
}

func buildDocIndex(doc *Document) *docIndex {
	idx := &docIndex{
		byFragment:  make(map[docFragment]map[string]*indexedNode),
		layersByID:  make(map[string]*rawLayer),
		nodeToLayer: make(map[*xmldoc.Element]*rawLayer),
	}
	for _, cat := range doc.categories {
		switch cat.tag {
		case "DIAG-LAYER-CONTAINER":
			containerFrag := docFragment{docName: cat.shortName, docType: "CONTAINER"}
			// Index container metadata/non-layer children first, without
			// descending into layer wrappers so layer subtrees are indexed
			// once with their owning *rawLayer preserved in every fragment.
			idx.indexNodeOnly(cat.source, cat.node, nil, []docFragment{containerFrag})
			for _, child := range cat.node.Children {
				switch child.Name {
				case "PROTOCOLS", "FUNCTIONAL-GROUPS", "ECU-SHARED-DATAS", "BASE-VARIANTS", "ECU-VARIANTS":
				default:
					idx.indexSubtree(cat.source, child, nil, []docFragment{containerFrag})
				}
			}

			layerSections := []struct {
				wrapper string
				tag     string
				kind    LayerKind
			}{
				{"PROTOCOLS", "PROTOCOL", LayerProtocol},
				{"FUNCTIONAL-GROUPS", "FUNCTIONAL-GROUP", LayerFunctionalGroup},
				{"ECU-SHARED-DATAS", "ECU-SHARED-DATA", LayerECUSharedData},
				{"BASE-VARIANTS", "BASE-VARIANT", LayerBaseVariant},
				{"ECU-VARIANTS", "ECU-VARIANT", LayerECUVariant},
			}
			for _, sec := range layerSections {
				for _, layerNode := range cat.node.Child(sec.wrapper).ChildrenNamed(sec.tag) {
					meta := extractMetadata(layerNode)
					layerFrag := docFragment{docName: meta.ShortName, docType: "LAYER"}
					// Also index under (container.SHORT-NAME, "LAYER") because
					// real-world files (including Eclipse OpenSOVD synthetic-odx)
					// sometimes set DOCREF to the container's SHORT-NAME with
					// DOCTYPE="LAYER".
					frags := []docFragment{layerFrag, containerFrag}
					if cat.shortName != "" && cat.shortName != meta.ShortName {
						frags = append(frags, docFragment{docName: cat.shortName, docType: "LAYER"})
					}
					layer := &rawLayer{
						info: LayerInfo{
							Metadata:  meta,
							Kind:      sec.kind,
							Container: cat.shortName,
						},
						source:    cat.source,
						node:      layerNode,
						fragments: frags,
					}
					idx.layers = append(idx.layers, layer)
					idx.nodeToLayer[layerNode] = layer
					idx.indexSubtree(cat.source, layerNode, layer, frags)
				}
			}

		case "COMPARAM-SUBSET":
			frag := docFragment{docName: cat.shortName, docType: "COMPARAM-SUBSET"}
			idx.comParams = append(idx.comParams, cat)
			idx.indexSubtree(cat.source, cat.node, nil, []docFragment{frag})

		case "COMPARAM-SPEC":
			frag := docFragment{docName: cat.shortName, docType: "COMPARAM-SPEC"}
			if isODX20(cat.modelVersion) || cat.node.Child("COMPARAMS") != nil || cat.node.Child("COMPLEX-COMPARAMS") != nil {
				idx.comParams = append(idx.comParams, cat)
				// In ODX 2.0.1 COMPARAM-SPEC holds COMPARAMS directly; allow
				// both COMPARAM-SPEC and COMPARAM-SUBSET docType lookups.
				idx.indexSubtree(cat.source, cat.node, nil, []docFragment{
					frag,
					{docName: cat.shortName, docType: "COMPARAM-SUBSET"},
				})
			} else {
				idx.comSpecs = append(idx.comSpecs, cat)
				idx.indexSubtree(cat.source, cat.node, nil, []docFragment{frag})
			}
		}
	}
	return idx
}

func (idx *docIndex) indexNodeOnly(source string, node *xmldoc.Element, layer *rawLayer, frags []docFragment) {
	if id := node.Attr("ID"); id != "" {
		entry := &indexedNode{source: source, node: node, layer: layer, fragments: frags}
		for _, frag := range frags {
			m := idx.byFragment[frag]
			if m == nil {
				m = make(map[string]*indexedNode)
				idx.byFragment[frag] = m
			}
			if existing, exists := m[id]; exists && existing != nil && existing.node != node {
				m[id] = nil // ambiguous duplicate ID within same fragment
			} else if !exists {
				m[id] = entry
			}
		}
	}
}

func (idx *docIndex) indexSubtree(source string, node *xmldoc.Element, layer *rawLayer, frags []docFragment) {
	idx.indexNodeOnly(source, node, layer, frags)
	for _, child := range node.Children {
		idx.indexSubtree(source, child, layer, frags)
	}
}

// resolveRef resolves an ODXLINK element (ID-REF with optional DOCREF/DOCTYPE)
// from within scopeFrags and optional importedLayers.
func (idx *docIndex) resolveRef(refNode *xmldoc.Element, scopeFrags []docFragment, imported []*rawLayer) (*indexedNode, error) {
	if refNode == nil {
		return nil, invalidf("reference element is missing")
	}
	idRef := refNode.Attr("ID-REF")
	if idRef == "" {
		return nil, invalidf("%s is missing ID-REF", refNode.Name)
	}
	docRef := refNode.Attr("DOCREF")
	docType := refNode.Attr("DOCTYPE")

	if docRef != "" {
		if docType == "" {
			return nil, invalidf("%s %q specifies DOCREF without DOCTYPE", refNode.Name, idRef)
		}
		frag := docFragment{docName: docRef, docType: docType}
		if entry, found, ambiguous := idx.lookupInFragment(frag, idRef); ambiguous {
			return nil, invalidf("%s %q in %s/%s is ambiguous (duplicate ID)", refNode.Name, idRef, docType, docRef)
		} else if found {
			return entry, nil
		}
		// Fallback: some ODX exporters use DOCTYPE="CONTAINER" when targeting a
		// layer or vice versa for the same DOCREF short-name.
		altType := ""
		switch docType {
		case "LAYER":
			altType = "CONTAINER"
		case "CONTAINER":
			altType = "LAYER"
		case "COMPARAM-SPEC":
			altType = "COMPARAM-SUBSET"
		case "COMPARAM-SUBSET":
			altType = "COMPARAM-SPEC"
		}
		if altType != "" {
			if entry, found, ambiguous := idx.lookupInFragment(docFragment{docName: docRef, docType: altType}, idRef); ambiguous {
				return nil, invalidf("%s %q in %s/%s is ambiguous (duplicate ID)", refNode.Name, idRef, altType, docRef)
			} else if found {
				return entry, nil
			}
		}
		return nil, invalidf("%s %q in %s/%s does not resolve", refNode.Name, idRef, docType, docRef)
	}

	// Local reference (no DOCREF): search current scope fragments first.
	for _, frag := range scopeFrags {
		if entry, found, ambiguous := idx.lookupInFragment(frag, idRef); ambiguous {
			return nil, invalidf("%s %q is ambiguous (duplicate ID)", refNode.Name, idRef)
		} else if found {
			return entry, nil
		}
	}
	// Search IMPORT-REFS layers (local scope extension).
	for _, imp := range imported {
		for _, frag := range imp.fragments {
			if entry, found, ambiguous := idx.lookupInFragment(frag, idRef); ambiguous {
				return nil, invalidf("%s %q via IMPORT-REF is ambiguous", refNode.Name, idRef)
			} else if found {
				return entry, nil
			}
		}
	}
	return nil, invalidf("%s %q does not resolve", refNode.Name, idRef)
}

func (idx *docIndex) lookupInFragment(frag docFragment, id string) (*indexedNode, bool, bool) {
	m := idx.byFragment[frag]
	if m == nil {
		return nil, false, false
	}
	entry, exists := m[id]
	if !exists {
		return nil, false, false
	}
	if entry == nil {
		return nil, false, true
	}
	return entry, true, false
}

// scopedNode pairs an XML element with the layer that owns it (for local
// ODXLINK scoping when resolving its child references).
type scopedNode struct {
	node      *xmldoc.Element
	layer     *rawLayer
	shortName string
}

type parentBinding struct {
	layer                 *rawLayer
	notInheritedDiagComms map[string]struct{}
	notInheritedDOPs      map[string]struct{}
	notInheritedTables    map[string]struct{}
	notInheritedGNRs      map[string]struct{}
}

// effectiveLayer holds the merged, inheritance-resolved view of one selected
// diagnostic layer.
type effectiveLayer struct {
	target            *rawLayer
	parents           []LayerInfo
	importedByLayer   map[*rawLayer][]*rawLayer
	diagComms         []scopedNode
	dopsBySN          map[string]scopedNode
	structuresBySN    map[string]scopedNode
	staticFieldsBySN  map[string]scopedNode
	eopFieldsBySN     map[string]scopedNode
	otherDOPsBySN     map[string]scopedNode // MUX, DTC-DOP, ENV-DATA-DESC, DYNAMIC-LENGTH-FIELD, etc.
	unitsBySN         map[string]scopedNode
	stateCharts       []scopedNode
	functionalClasses []scopedNode
	comParamRefs      []comParamBinding
	protocols         map[string]*rawLayer
}

func buildEffectiveLayer(doc *Document, target *rawLayer, db *Database) *effectiveLayer {
	eff := &effectiveLayer{
		target:           target,
		importedByLayer:  make(map[*rawLayer][]*rawLayer),
		dopsBySN:         make(map[string]scopedNode),
		structuresBySN:   make(map[string]scopedNode),
		staticFieldsBySN: make(map[string]scopedNode),
		eopFieldsBySN:    make(map[string]scopedNode),
		otherDOPsBySN:    make(map[string]scopedNode),
		unitsBySN:        make(map[string]scopedNode),
		protocols:        make(map[string]*rawLayer),
	}

	// Precompute IMPORT-REFS for layers encountered in the hierarchy.
	visitedParents := make(map[*rawLayer]bool)
	seenParents := make(map[*rawLayer]bool)
	eff.collectParentsAndImports(doc.index, target, visitedParents, seenParents, db)

	// Merge value-inherited collections.
	eff.diagComms = eff.mergeNamed(doc.index, target,
		func(l *rawLayer) []scopedNode { return localDiagComms(doc.index, l, eff.importedByLayer[l], db) },
		func(p parentBinding) map[string]struct{} { return p.notInheritedDiagComms },
		db, "DIAG-COMMS",
	)
	eff.functionalClasses = eff.mergeNamed(doc.index, target,
		func(l *rawLayer) []scopedNode { return localChildren(l, "FUNCT-CLASSS", "FUNCT-CLASS") },
		nil, db, "FUNCT-CLASSS",
	)
	eff.stateCharts = eff.mergeNamed(doc.index, target,
		func(l *rawLayer) []scopedNode { return localChildren(l, "STATE-CHARTS", "STATE-CHART") },
		nil, db, "STATE-CHARTS",
	)

	// DDDS collections (subject to NOT-INHERITED-DOPS).
	notDops := func(p parentBinding) map[string]struct{} { return p.notInheritedDOPs }
	for _, s := range eff.mergeNamed(doc.index, target,
		func(l *rawLayer) []scopedNode { return localDDDS(l, "DATA-OBJECT-PROPS", "DATA-OBJECT-PROP") },
		notDops, db, "DATA-OBJECT-PROPS") {
		eff.dopsBySN[s.shortName] = s
	}
	for _, s := range eff.mergeNamed(doc.index, target,
		func(l *rawLayer) []scopedNode { return localDDDS(l, "STRUCTURES", "STRUCTURE") },
		notDops, db, "STRUCTURES") {
		eff.structuresBySN[s.shortName] = s
	}
	for _, s := range eff.mergeNamed(doc.index, target,
		func(l *rawLayer) []scopedNode { return localDDDS(l, "STATIC-FIELDS", "STATIC-FIELD") },
		notDops, db, "STATIC-FIELDS") {
		eff.staticFieldsBySN[s.shortName] = s
	}
	for _, s := range eff.mergeNamed(doc.index, target,
		func(l *rawLayer) []scopedNode { return localDDDS(l, "END-OF-PDU-FIELDS", "END-OF-PDU-FIELD") },
		notDops, db, "END-OF-PDU-FIELDS") {
		eff.eopFieldsBySN[s.shortName] = s
	}
	for _, kind := range [][2]string{
		{"MUXS", "MUX"},
		{"DTC-DOPS", "DTC-DOP"},
		{"DYNAMIC-LENGTH-FIELDS", "DYNAMIC-LENGTH-FIELD"},
		{"DYNAMIC-ENDMARKER-FIELDS", "DYNAMIC-ENDMARKER-FIELD"},
		{"ENV-DATA-DESCS", "ENV-DATA-DESC"},
		{"ENV-DATAS", "ENV-DATA"},
	} {
		for _, s := range eff.mergeNamed(doc.index, target,
			func(l *rawLayer) []scopedNode { return localDDDS(l, kind[0], kind[1]) },
			notDops, db, kind[0]) {
			eff.otherDOPsBySN[s.shortName] = s
		}
	}
	for _, s := range eff.mergeNamed(doc.index, target,
		func(l *rawLayer) []scopedNode { return localUnits(l) },
		nil, db, "UNITS") {
		eff.unitsBySN[s.shortName] = s
	}

	eff.comParamRefs = eff.mergeComParams(doc.index, target, db)
	return eff
}

func (eff *effectiveLayer) collectParentsAndImports(
	idx *docIndex,
	layer *rawLayer,
	active map[*rawLayer]bool,
	seen map[*rawLayer]bool,
	db *Database,
) {
	if active[layer] {
		db.report(layer.info.ShortName, layer.info.Metadata, DiagnosticInheritance,
			sourceError(layer.source, invalidf("cyclic PARENT-REF involving layer %q", layer.info.ShortName)))
		return
	}
	active[layer] = true
	defer delete(active, layer)

	if layer.info.Kind == LayerProtocol {
		eff.protocols[layer.info.ShortName] = layer
	}

	if _, done := eff.importedByLayer[layer]; !done {
		var imports []*rawLayer
		for _, impRef := range layer.node.Child("IMPORT-REFS").ChildrenNamed("IMPORT-REF") {
			entry, err := idx.resolveRef(impRef, layer.fragments, nil)
			if err != nil {
				db.report(layer.info.ShortName+"/IMPORT-REFS", layer.info.Metadata, DiagnosticReference, sourceError(layer.source, err))
				continue
			}
			impLayer := idx.nodeToLayer[entry.node]
			if impLayer == nil {
				db.report(layer.info.ShortName+"/IMPORT-REFS", layer.info.Metadata, DiagnosticReference,
					sourceError(layer.source, invalidf("IMPORT-REF %q does not point to a diagnostic layer", impRef.Attr("ID-REF"))))
				continue
			}
			imports = append(imports, impLayer)
		}
		eff.importedByLayer[layer] = imports
	}

	for _, parentRef := range layer.node.Child("PARENT-REFS").ChildrenNamed("PARENT-REF") {
		entry, err := idx.resolveRef(parentRef, layer.fragments, eff.importedByLayer[layer])
		if err != nil {
			db.report(layer.info.ShortName+"/PARENT-REFS", layer.info.Metadata, DiagnosticReference, sourceError(layer.source, err))
			continue
		}
		parentLayer := idx.nodeToLayer[entry.node]
		if parentLayer == nil {
			db.report(layer.info.ShortName+"/PARENT-REFS", layer.info.Metadata, DiagnosticReference,
				sourceError(layer.source, invalidf("PARENT-REF %q does not point to a diagnostic layer", parentRef.Attr("ID-REF"))))
			continue
		}
		if active[parentLayer] {
			db.report(layer.info.ShortName+"/PARENT-REFS", layer.info.Metadata, DiagnosticInheritance,
				sourceError(layer.source, invalidf("cyclic PARENT-REF from %q to %q", layer.info.ShortName, parentLayer.info.ShortName)))
			continue
		}
		if !seen[parentLayer] {
			seen[parentLayer] = true
			eff.parents = append(eff.parents, parentLayer.info)
		}
		eff.collectParentsAndImports(idx, parentLayer, active, seen, db)
	}
}

func (eff *effectiveLayer) parentBindings(idx *docIndex, layer *rawLayer, active map[*rawLayer]bool) []parentBinding {
	var bindings []parentBinding
	for _, parentRef := range layer.node.Child("PARENT-REFS").ChildrenNamed("PARENT-REF") {
		entry, err := idx.resolveRef(parentRef, layer.fragments, eff.importedByLayer[layer])
		if err != nil {
			continue
		}
		parentLayer := idx.nodeToLayer[entry.node]
		if parentLayer == nil || active[parentLayer] {
			continue
		}
		bindings = append(bindings, parentBinding{
			layer:                 parentLayer,
			notInheritedDiagComms: collectSNRefs(parentRef.Child("NOT-INHERITED-DIAG-COMMS"), "NOT-INHERITED-DIAG-COMM", "DIAG-COMM-SNREF"),
			notInheritedDOPs:      collectSNRefs(parentRef.Child("NOT-INHERITED-DOPS"), "NOT-INHERITED-DOP", "DOP-BASE-SNREF"),
			notInheritedTables:    collectSNRefs(parentRef.Child("NOT-INHERITED-TABLES"), "NOT-INHERITED-TABLE", "TABLE-SNREF"),
			notInheritedGNRs:      collectSNRefs(parentRef.Child("NOT-INHERITED-GLOBAL-NEG-RESPONSES"), "NOT-INHERITED-GLOBAL-NEG-RESPONSE", "GLOBAL-NEG-RESPONSE-SNREF"),
		})
	}
	// Sort ascending by inheritance priority so higher-priority parents overwrite lower.
	sort.SliceStable(bindings, func(i, j int) bool {
		return layerPriority(bindings[i].layer.info.Kind) < layerPriority(bindings[j].layer.info.Kind)
	})
	return bindings
}

func collectSNRefs(wrapper *xmldoc.Element, itemTag, refTag string) map[string]struct{} {
	if wrapper == nil {
		return nil
	}
	var excluded map[string]struct{}
	for _, item := range wrapper.ChildrenNamed(itemTag) {
		sn := item.Child(refTag).Attr("SHORT-NAME")
		if sn == "" {
			continue
		}
		if excluded == nil {
			excluded = make(map[string]struct{})
		}
		excluded[sn] = struct{}{}
	}
	return excluded
}

func (eff *effectiveLayer) mergeNamed(
	idx *docIndex,
	layer *rawLayer,
	localFn func(*rawLayer) []scopedNode,
	excludeFn func(parentBinding) map[string]struct{},
	db *Database,
	section string,
) []scopedNode {
	return eff.mergeNamedRec(idx, layer, localFn, excludeFn, make(map[*rawLayer]bool), db, section)
}

func (eff *effectiveLayer) mergeNamedRec(
	idx *docIndex,
	layer *rawLayer,
	localFn func(*rawLayer) []scopedNode,
	excludeFn func(parentBinding) map[string]struct{},
	active map[*rawLayer]bool,
	db *Database,
	section string,
) []scopedNode {
	if active[layer] {
		return nil
	}
	active[layer] = true
	defer delete(active, layer)

	type mergedEntry struct {
		item   scopedNode
		parent *rawLayer
		prio   int
	}
	local := localFn(layer)
	localNames := make(map[string]struct{}, len(local))
	for _, item := range local {
		if item.shortName != "" {
			localNames[item.shortName] = struct{}{}
		}
	}

	order := make([]string, 0)
	byName := make(map[string]mergedEntry)

	for _, binding := range eff.parentBindings(idx, layer, active) {
		var excluded map[string]struct{}
		if excludeFn != nil {
			excluded = excludeFn(binding)
		}
		inherited := eff.mergeNamedRec(idx, binding.layer, localFn, excludeFn, active, db, section)
		prio := layerPriority(binding.layer.info.Kind)
		for _, item := range inherited {
			if item.shortName == "" {
				continue
			}
			if _, skip := excluded[item.shortName]; skip {
				continue
			}
			prev, exists := byName[item.shortName]
			if !exists {
				order = append(order, item.shortName)
				byName[item.shortName] = mergedEntry{item: item, parent: binding.layer, prio: prio}
				continue
			}
			if prio > prev.prio {
				byName[item.shortName] = mergedEntry{item: item, parent: binding.layer, prio: prio}
				continue
			}
			if prio < prev.prio {
				continue
			}
			// Same-priority collision between two parents: allowed if locally
			// overridden or if both point to the exact same XML element.
			if _, overridden := localNames[item.shortName]; overridden || prev.item.node == item.node {
				continue
			}
			if layer == eff.target {
				db.report(fmt.Sprintf("%s/%s/%s", layer.info.ShortName, section, item.shortName),
					extractMetadata(item.node), DiagnosticInheritance,
					sourceError(layer.source, invalidf("inheritance conflict for %s %q between parent layers %q and %q",
						section, item.shortName, prev.parent.info.ShortName, binding.layer.info.ShortName)))
			}
		}
	}

	// Local definitions override inherited ones.
	for _, item := range local {
		if item.shortName == "" {
			continue
		}
		if _, exists := byName[item.shortName]; !exists {
			order = append(order, item.shortName)
		}
		byName[item.shortName] = mergedEntry{item: item, parent: layer, prio: layerPriority(layer.info.Kind) + 1000}
	}

	result := make([]scopedNode, 0, len(order))
	for _, sn := range order {
		result = append(result, byName[sn].item)
	}
	return result
}

func localDiagComms(idx *docIndex, layer *rawLayer, imports []*rawLayer, db *Database) []scopedNode {
	wrapper := layer.node.Child("DIAG-COMMS")
	if wrapper == nil {
		return nil
	}
	var out []scopedNode
	for _, child := range wrapper.Children {
		switch child.Name {
		case "DIAG-SERVICE", "SINGLE-ECU-JOB":
			out = append(out, scopedNode{node: child, layer: layer, shortName: child.ChildText("SHORT-NAME")})
		case "DIAG-COMM-REF":
			entry, err := idx.resolveRef(child, layer.fragments, imports)
			if err != nil {
				db.report(layer.info.ShortName+"/DIAG-COMMS", layer.info.Metadata, DiagnosticReference, sourceError(layer.source, err))
				continue
			}
			targetLayer := entry.layer
			if targetLayer == nil {
				targetLayer = layer
			}
			out = append(out, scopedNode{node: entry.node, layer: targetLayer, shortName: entry.node.ChildText("SHORT-NAME")})
		}
	}
	return out
}

func localChildren(layer *rawLayer, wrapperTag, itemTag string) []scopedNode {
	var out []scopedNode
	for _, child := range layer.node.Child(wrapperTag).ChildrenNamed(itemTag) {
		out = append(out, scopedNode{node: child, layer: layer, shortName: child.ChildText("SHORT-NAME")})
	}
	return out
}

func localDDDS(layer *rawLayer, wrapperTag, itemTag string) []scopedNode {
	ddds := layer.node.Child("DIAG-DATA-DICTIONARY-SPEC")
	if ddds == nil {
		return nil
	}
	var out []scopedNode
	for _, child := range ddds.Child(wrapperTag).ChildrenNamed(itemTag) {
		out = append(out, scopedNode{node: child, layer: layer, shortName: child.ChildText("SHORT-NAME")})
	}
	return out
}

func localUnits(layer *rawLayer) []scopedNode {
	ddds := layer.node.Child("DIAG-DATA-DICTIONARY-SPEC")
	if ddds == nil {
		return nil
	}
	unitSpec := ddds.Child("UNIT-SPEC")
	if unitSpec == nil {
		return nil
	}
	var out []scopedNode
	for _, child := range unitSpec.Child("UNITS").ChildrenNamed("UNIT") {
		out = append(out, scopedNode{node: child, layer: layer, shortName: child.ChildText("SHORT-NAME")})
	}
	return out
}
