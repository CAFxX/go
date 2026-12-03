// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package ld

import (
	"bytes"
	"cmd/internal/objabi"
	"index/suffixarray"
	"internal/abi"
	"sort"
	"strings"

	"cmd/link/internal/loader"
	"cmd/link/internal/sym"
)

// scsContainmentIndexBudget bounds memory used by the suffix index for
// finding strings already contained in longer immutable objects.
const scsContainmentIndexBudget int64 = 8 << 20

// scsMaxContainmentMatches limits work for highly repetitive byte strings.
const scsMaxContainmentMatches = 128

// scsPairBudget bounds the total input bytes examined while constructing the
// pairwise-overlap graph. Above this budget we still pack every input, but use
// a cheaper deterministic ordering rather than doing quadratic work.
const scsPairBudget int64 = 64 << 20

// Keep optional packing attempts substantially below the linker's general
// per-symbol data cutoff. Materialization builds a second byte buffer, so its
// temporary memory use must be bounded independently of the SCS search.
const scsMaxPackSize int64 = 16 << 20
const scsMaxMaterializedSize int64 = 32 << 20
const scsMaxItems = 1 << 16
const scsMaxRelocs = 1 << 19

// scsMaxPairwiseWindow bounds the number of nearby candidates considered
// on either side of an item when building the overlap graph.
const scsMaxPairwiseWindow = 64

// scsMaxEdgesPerItem bounds the overlap graph size. Keeping a few alternatives
// per source is enough for the greedy path construction while avoiding a dense
// graph for inputs with many repeated prefixes.
const scsMaxEdgesPerItem = 8

type scsItem struct {
	sym    loader.Sym
	name   string
	data   []byte
	align  int32
	relocs []scsReloc
}

// scsReloc is the complete semantic identity of a relocation as it
// participates in SCS overlap decisions. The offset is relative to the
// containing item (or packed blob).
type scsReloc struct {
	off     int32
	size    uint8
	typ     objabi.RelocType
	add     int64
	sym     loader.Sym
	weak    bool
	variant sym.RelocVariant
}

func scsRelocLess(a, b scsReloc) bool {
	if a.off != b.off {
		return a.off < b.off
	}
	if a.size != b.size {
		return a.size < b.size
	}
	if a.typ != b.typ {
		return a.typ < b.typ
	}
	if a.add != b.add {
		return a.add < b.add
	}
	if a.sym != b.sym {
		return a.sym < b.sym
	}
	if a.weak != b.weak {
		return !a.weak
	}
	return a.variant < b.variant
}

// scsRelocsPositionIndependent allows only absolute address relocations in
// packed initializers. Place-dependent relocations (for example R_PCREL) can
// change their value when two source symbols are assigned the same bytes.
func scsRelocsPositionIndependent(relocs []scsReloc) bool {
	for _, reloc := range relocs {
		if reloc.size != 0 && reloc.typ != objabi.R_ADDR {
			return false
		}
	}
	return true
}

// isSCSLinkerStringName identifies string payloads with reserved names
// synthesized by the linker.
func isSCSLinkerStringName(name string) bool {
	return name == "go:link.thispluginpath" ||
		name == "go:link.thismodulename" ||
		strings.HasPrefix(name, "go:link.pkgname.") ||
		strings.HasPrefix(name, "go:link.pkglinkhash.") ||
		strings.HasPrefix(name, "go:link.libname.") ||
		strings.HasPrefix(name, "go:link.linkhash.")
}

// isSCSLinkerString reports whether s is private string backing storage
// synthesized by the linker. The -X form is identified by its backing-name
// suffix and the actual Go string type of the corresponding variable.
func (state *dodataState) isSCSLinkerString(s loader.Sym) bool {
	ldr := state.ctxt.loader
	name := ldr.SymName(s)
	if isSCSLinkerStringName(name) {
		return true
	}
	if !strings.HasSuffix(name, ".str") {
		return false
	}
	variable := ldr.Lookup(strings.TrimSuffix(name, ".str"), 0)
	if variable == 0 {
		return false
	}
	goType := ldr.SymGoType(variable)
	return goType != 0 && ldr.SymName(goType) == "type:string"
}

// isSCSArrayInitializer reports whether s is a compiler-marked, read-only
// array initializer. Slice literal backing stores have array types as well.
func (state *dodataState) isSCSArrayInitializer(s loader.Sym) bool {
	ldr := state.ctxt.loader
	typ := ldr.SymGoType(s)
	if typ == 0 {
		return false
	}
	data := ldr.Data(typ)
	if len(data) < 2*state.ctxt.Arch.PtrSize+8 {
		return false
	}
	return decodetypeKind(state.ctxt.Arch, data) == abi.Array
}

type scsEdge struct {
	from, to int
	overlap  int
}

// scsFitsMaterializationBudget bounds the pessimistic output size before
// building a packed copy. Each item can require up to align-1 padding bytes.
func scsFitsMaterializationBudget(items []scsItem) bool {
	var worstCase int64
	for _, item := range items {
		align := int64(item.align)
		if align < 1 {
			align = 1
		}
		worstCase += int64(len(item.data)) + align - 1
		if worstCase > scsMaxMaterializedSize {
			return false
		}
	}
	return true
}

// buildSCS constructs a deterministic greedy common superstring for items.
// Exact shortest common superstring is NP-hard. This uses a greedy maximum-
// overlap path heuristic, followed by alignment-aware materialization. The
// pairwise graph is bounded by a candidate window and work budget;
// large inputs still receive deterministic overlap searches.
//
// Every returned offset is aligned for its corresponding item. The result
// includes any padding required to preserve symbol alignment.
func buildSCS(items []scsItem) ([]byte, map[loader.Sym]int64, int32) {
	data, offsets, maxAlign, _ := buildSCSWithRelocs(items)
	return data, offsets, maxAlign
}

func buildSCSWithRelocs(items []scsItem) ([]byte, map[loader.Sym]int64, int32, []scsReloc) {
	items = append([]scsItem(nil), items...)
	for i := range items {
		items[i].relocs = append([]scsReloc(nil), items[i].relocs...)
		sort.Slice(items[i].relocs, func(a, b int) bool {
			return scsRelocLess(items[i].relocs[a], items[i].relocs[b])
		})
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if len(a.data) != len(b.data) {
			return len(a.data) > len(b.data)
		}
		if c := bytes.Compare(a.data, b.data); c != 0 {
			return c < 0
		}
		if a.align != b.align {
			return a.align > b.align
		}
		if a.name != b.name {
			return a.name < b.name
		}
		return a.sym < b.sym
	})

	var maxAlign int32 = 1
	for i := range items {
		if items[i].align < 1 {
			items[i].align = 1
		}
		if items[i].align > maxAlign {
			maxAlign = items[i].align
		}
	}

	// First eliminate objects already contained in longer objects. A single
	// suffix-array index avoids repeatedly scanning the growing superstring
	// for every short string. Items are length-sorted, so containers are
	// always processed before the objects they contain.
	independent, containers, innerOffsets := removeContainedSCSItems(items)
	order := scsOrder(independent)
	data, offsets, relocs := materializeSCS(independent, order)
	for i, container := range containers {
		if container >= 0 {
			offsets[items[i].sym] = offsets[items[container].sym] + int64(innerOffsets[i])
		}
	}
	return data, offsets, maxAlign, relocs
}

// scsRange identifies one original input in the concatenated suffix-index
// corpus. Matches crossing item boundaries are never considered containment.
type scsRange struct {
	start, end int
	item       int
}

// removeContainedSCSItems removes strings that occur wholly within a longer
// input at an offset satisfying the contained symbol's alignment. It returns
// independent inputs, and for each removed item the containing input and
// interior offset. Containers always precede their children in items.
func removeContainedSCSItems(items []scsItem) ([]scsItem, []int, []int) {
	containers := make([]int, len(items))
	innerOffsets := make([]int, len(items))
	for i := range containers {
		containers[i] = -1
	}

	var corpus []byte
	var ranges []scsRange
	for i, item := range items {
		if len(item.data) == 0 || int64(len(corpus))+int64(len(item.data)) > scsContainmentIndexBudget {
			continue
		}
		start := len(corpus)
		corpus = append(corpus, item.data...)
		ranges = append(ranges, scsRange{start: start, end: len(corpus), item: i})
	}
	if len(corpus) == 0 {
		return items, containers, innerOffsets
	}

	index := suffixarray.New(corpus)
	independent := make([]scsItem, 0, len(items))
	for i, item := range items {
		if len(item.data) == 0 {
			independent = append(independent, item)
			continue
		}

		align := int(item.align)
		if align < 1 {
			align = 1
		}
		for _, pos := range index.Lookup(item.data, scsMaxContainmentMatches) {
			// Find the input whose corpus range contains the match start.
			r := sort.Search(len(ranges), func(k int) bool { return ranges[k].end > pos })
			if r == len(ranges) {
				continue
			}
			match := ranges[r]
			if pos < match.start || pos+len(item.data) > match.end || match.item >= i {
				continue
			}
			inner := pos - match.start
			if inner%align != 0 {
				continue
			}
			// The containing symbol's start must also preserve the child's
			// alignment. It is not enough for the interior offset alone to
			// be aligned, since the container may itself be placed at a
			// weaker alignment within the packed blob.
			containerAlign := int(items[match.item].align)
			if containerAlign < align || containerAlign%align != 0 {
				continue
			}
			// Byte containment is insufficient for relocated data. Every
			// relocation touching the child range must be wholly contained
			// and have the same relocation expression in both symbols.
			if !scsRelocsMatchAt(items[match.item].relocs, items[i].relocs, inner, 0, len(item.data)) {
				continue
			}
			containers[i] = match.item
			innerOffsets[i] = inner
			break
		}
		if containers[i] < 0 {
			independent = append(independent, item)
		}
	}
	return independent, containers, innerOffsets
}

// scsOrder builds paths from the strongest directed suffix/prefix overlaps.
// Edges are greedily selected in descending overlap order, with at most one
// successor and predecessor per item and no cycles.
func scsOrder(items []scsItem) []int {
	n := len(items)
	if n < 2 {
		if n == 0 {
			return nil
		}
		return []int{0}
	}
	// Bound pairwise overlap work for large input sets by considering a
	// deterministic neighborhood in the size/content-sorted item list.
	// This still finds useful overlaps in large binaries instead of disabling
	// SCS entirely once the number of strings crosses a fixed threshold.
	var totalSize int64
	for _, item := range items {
		totalSize += int64(len(item.data))
	}
	window := n - 1
	if window > scsMaxPairwiseWindow {
		window = scsMaxPairwiseWindow
	}
	if totalSize > 0 {
		budgetWindow := int(scsPairBudget / (4 * totalSize))
		if budgetWindow < window {
			window = budgetWindow
		}
	}
	if window < 1 {
		return identityOrder(n)
	}

	edges := make([]scsEdge, 0, n*2)
	var work int64
	var prefix []int
	tooExpensive := false
	for i := range items {
		best := make([]scsEdge, 0, scsMaxEdgesPerItem)
		jStart := i - window
		if jStart < 0 {
			jStart = 0
		}
		jEnd := i + window + 1
		if jEnd > n {
			jEnd = n
		}
		for j := jStart; j < jEnd; j++ {
			if i == j || len(items[i].data) == 0 || len(items[j].data) == 0 {
				continue
			}
			work += int64(len(items[i].data) + len(items[j].data))
			if work > scsPairBudget {
				tooExpensive = true
				break
			}
			overlap, nextPrefix := suffixPrefixOverlapWithRelocs(
				items[i].data, items[j].data, 1, prefix,
				items[i].relocs, items[j].relocs)
			prefix = nextPrefix
			if overlap == 0 {
				continue
			}
			edge := scsEdge{from: i, to: j, overlap: overlap}
			if len(best) < scsMaxEdgesPerItem {
				best = append(best, edge)
				continue
			}
			// Keep only the strongest outgoing alternatives while scanning;
			// repeated short prefixes must not create a dense temporary graph.
			weakest := 0
			for k := 1; k < len(best); k++ {
				if best[k].overlap < best[weakest].overlap ||
					(best[k].overlap == best[weakest].overlap && best[k].to > best[weakest].to) {
					weakest = k
				}
			}
			if edge.overlap > best[weakest].overlap ||
				(edge.overlap == best[weakest].overlap && edge.to < best[weakest].to) {
				best[weakest] = edge
			}
		}
		if tooExpensive {
			break
		}
		sort.Slice(best, func(i, j int) bool {
			if best[i].overlap != best[j].overlap {
				return best[i].overlap > best[j].overlap
			}
			return best[i].to < best[j].to
		})
		edges = append(edges, best...)
	}
	if tooExpensive {
		return identityOrder(n)
	}

	sort.Slice(edges, func(i, j int) bool {
		a, b := edges[i], edges[j]
		if a.overlap != b.overlap {
			return a.overlap > b.overlap
		}
		if a.from != b.from {
			return a.from < b.from
		}
		return a.to < b.to
	})

	next := make([]int, n)
	prev := make([]int, n)
	parent := make([]int, n)
	for i := range items {
		next[i], prev[i], parent[i] = -1, -1, i
	}
	var find func(int) int
	find = func(x int) int {
		if parent[x] != x {
			parent[x] = find(parent[x])
		}
		return parent[x]
	}

	for _, edge := range edges {
		i, j := edge.from, edge.to
		if next[i] != -1 || prev[j] != -1 {
			continue
		}
		ri, rj := find(i), find(j)
		if ri == rj {
			continue // joining these paths would create a cycle
		}
		next[i] = j
		prev[j] = i
		parent[ri] = rj
	}

	// Materialize the selected paths in a deterministic order. Starting each
	// path at a node with no predecessor ensures every item is emitted once.
	order := make([]int, 0, n)
	for start := range items {
		if prev[start] != -1 {
			continue
		}
		for i := start; i != -1; i = next[i] {
			order = append(order, i)
		}
	}
	// The graph is a collection of paths, so every node must have appeared.
	// Keep a defensive fallback rather than silently dropping a symbol.
	if len(order) != n {
		return identityOrder(n)
	}
	return order
}

func identityOrder(n int) []int {
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	return order
}

// materializeSCS appends items in the supplied order, preserving each item's
// alignment and reusing any aligned occurrence already present in the blob.
func materializeSCS(items []scsItem, order []int) ([]byte, map[loader.Sym]int64, []scsReloc) {
	offsets := make(map[loader.Sym]int64, len(items))
	var data []byte
	var relocs []scsReloc
	var prefix []int

	for _, idx := range order {
		item := items[idx]
		if len(item.data) == 0 {
			offsets[item.sym] = 0
			continue
		}
		align := int(item.align)
		if align < 1 {
			align = 1
		}

		overlap, nextPrefix := suffixPrefixOverlapWithRelocs(
			data, item.data, align, prefix, relocs, item.relocs)
		prefix = nextPrefix
		var itemStart int
		if overlap == 0 {
			padding := (align - len(data)%align) % align
			if padding != 0 {
				data = append(data, make([]byte, padding)...)
			}
			itemStart = len(data)
			offsets[item.sym] = int64(itemStart)
			data = append(data, item.data...)
		} else {
			itemStart = len(data) - overlap
			offsets[item.sym] = int64(itemStart)
			data = append(data, item.data[overlap:]...)
		}

		// Relocations wholly inside the overlap are already represented by
		// identical expressions in the packed prefix. Append only the
		// relocations belonging to the newly emitted suffix.
		firstNewReloc := len(relocs)
		for _, reloc := range item.relocs {
			if overlap > 0 && (int(reloc.off) < overlap ||
				(reloc.size == 0 && int(reloc.off) == overlap)) {
				continue
			}
			reloc.off += int32(itemStart)
			relocs = append(relocs, reloc)
		}
		// New relocations are at or after the previous blob end. Re-sort only
		// the appended suffix and any existing records at its first offset.
		// This preserves full relocation-expression order for subsequent
		// binary-searched overlap checks without sorting the entire table for
		// every item.
		if len(relocs) > firstNewReloc {
			firstOff := relocs[firstNewReloc].off
			mergeStart := sort.Search(firstNewReloc, func(i int) bool {
				return relocs[i].off >= firstOff
			})
			sort.Slice(relocs[mergeStart:], func(i, j int) bool {
				return scsRelocLess(relocs[mergeStart+i], relocs[mergeStart+j])
			})
		}
	}
	return data, offsets, relocs
}

// suffixPrefixOverlap returns the longest suffix of dst that is also a
// prefix of src, constrained so the corresponding src start is aligned.
// prefix is reused between calls to avoid one allocation per comparison.
func suffixPrefixOverlap(dst, src []byte, align int, prefix []int) (int, []int) {
	return suffixPrefixOverlapWithRelocs(dst, src, align, prefix, nil, nil)
}

// suffixPrefixOverlapWithRelocs is suffixPrefixOverlap with relocation-aware
// matching. Relocations in the shared region must be complete and identical;
// a relocation that straddles either boundary prevents that overlap.
func suffixPrefixOverlapWithRelocs(dst, src []byte, align int, prefix []int, dstRelocs, srcRelocs []scsReloc) (int, []int) {
	dstLen := len(dst)
	if dstLen == 0 || len(src) == 0 {
		return 0, prefix
	}
	if align < 1 {
		align = 1
	}
	if len(dst) > len(src) {
		dst = dst[dstLen-len(src):]
	}

	if cap(prefix) < len(src) {
		prefix = make([]int, len(src))
	} else {
		prefix = prefix[:len(src)]
	}
	prefix[0] = 0
	for i, j := 1, 0; i < len(src); i++ {
		for j > 0 && src[i] != src[j] {
			j = prefix[j-1]
		}
		if src[i] == src[j] {
			j++
		}
		prefix[i] = j
	}

	j := 0
	for _, b := range dst {
		for j > 0 && (j == len(src) || src[j] != b) {
			j = prefix[j-1]
		}
		if j < len(src) && src[j] == b {
			j++
		}
	}
	for j > 0 {
		start := dstLen - j
		if start%align == 0 && scsRelocsMatchAt(dstRelocs, srcRelocs, start, 0, j) {
			return j, prefix
		}
		j = prefix[j-1]
	}
	return 0, prefix
}

// scsRelocsMatchAt reports whether relocation expressions intersecting
// [dstStart, dstStart+size) and [srcStart, srcStart+size) are equivalent.
// Relocation fields may not be partially overlapped. Zero-width marker
// relocations are matched by their position and all their metadata.
// nextSCSReloc returns the next relocation intersecting [start, end).
// Non-marker relocations must be wholly contained in the range. Marker
// relocations at end are included because they are part of symbol identity.
// The input slice is sorted by scsRelocLess.
func nextSCSReloc(relocs []scsReloc, index *int, start, end int) (scsReloc, bool, bool) {
	// Relocation widths are uint8, so no relocation beginning more than
	// 255 bytes before start can intersect the range. Relocs are sorted by
	// offset before matching.
	if *index == 0 && len(relocs) != 0 {
		minStart := start - 255
		*index = sort.Search(len(relocs), func(i int) bool {
			return int(relocs[i].off) >= minStart
		})
	}
	for *index < len(relocs) {
		reloc := relocs[*index]
		*index = *index + 1
		off := int(reloc.off)
		if off > end || (reloc.size != 0 && off >= end) {
			return scsReloc{}, false, true
		}
		if reloc.size == 0 {
			if off < start {
				continue
			}
		} else {
			relocEnd := off + int(reloc.size)
			if relocEnd <= start {
				continue
			}
			if off < start || relocEnd > end {
				return scsReloc{}, false, false
			}
		}
		return reloc, true, true
	}
	return scsReloc{}, false, true
}

// scsRelocsMatchAt reports whether relocation expressions intersecting
// [dstStart, dstStart+size) and [srcStart, srcStart+size) are equivalent.
// Relocation fields may not be partially overlapped.
func scsRelocsMatchAt(dstRelocs, srcRelocs []scsReloc, dstStart, srcStart, size int) bool {
	if len(dstRelocs) == 0 && len(srcRelocs) == 0 {
		return true
	}
	dstIndex, srcIndex := 0, 0
	dstEnd, srcEnd := dstStart+size, srcStart+size
	for {
		dst, haveDst, validDst := nextSCSReloc(dstRelocs, &dstIndex, dstStart, dstEnd)
		src, haveSrc, validSrc := nextSCSReloc(srcRelocs, &srcIndex, srcStart, srcEnd)
		if !validDst || !validSrc || haveDst != haveSrc {
			return false
		}
		if !haveDst {
			return true
		}
		if dst.off-int32(dstStart) != src.off-int32(srcStart) ||
			dst.size != src.size || dst.typ != src.typ || dst.add != src.add ||
			dst.sym != src.sym || dst.weak != src.weak || dst.variant != src.variant {
			return false
		}
	}
}
// makeSCSItem snapshots the complete contents and relocation expressions of a
// symbol. Missing trailing data bytes are zero-filled, as they are when the
// linker emits the original symbol.
func (state *dodataState) makeSCSItem(s loader.Sym) (scsItem, bool) {
	ldr := state.ctxt.loader
	size := ldr.SymSize(s)
	if size <= 0 || size > scsMaxPackSize || uint64(size) > uint64(^uint(0)>>1) {
		return scsItem{}, false
	}
	data := ldr.Data(s)
	relocs := ldr.Relocs(s)
	if int64(len(data)) > size || (len(data) == 0 && relocs.Count() == 0) ||
		relocs.Count() > scsMaxRelocs {
		return scsItem{}, false
	}
	align := symalign(ldr, s)
	if align < 1 {
		align = 1
	}
	// A malformed or unusual object alignment must not cause an enormous
	// padding allocation during materialization.
	if int64(align) > scsMaxPackSize {
		return scsItem{}, false
	}
	fullData := data
	if int64(len(data)) < size {
		fullData = make([]byte, int(size))
		copy(fullData, data)
	}

	item := scsItem{
		sym:   s,
		name:  ldr.SymName(s),
		data:  fullData,
		align: align,
	}
	for i := 0; i < relocs.Count(); i++ {
		r := relocs.At(i)
		off := int64(r.Off())
		if off < 0 || off > size || off+int64(r.Siz()) > size {
			return scsItem{}, false
		}
		item.relocs = append(item.relocs, scsReloc{
			off:     r.Off(),
			size:    r.Siz(),
			typ:     r.Type(),
			add:     r.Add(),
			sym:     r.Sym(),
			weak:    r.Weak(),
			variant: ldr.RelocVariant(s, i),
		})
	}
	sort.Slice(item.relocs, func(i, j int) bool {
		return scsRelocLess(item.relocs[i], item.relocs[j])
	})
	return item, true
}

// packSCSGroup packs eligible immutable symbols from sourceTypes into one
// blob of packType. Relocations are moved to the blob with adjusted offsets;
// relocation variants and weak flags are preserved.
func (state *dodataState) packSCSGroup(packType sym.SymKind, name string, sourceTypes []sym.SymKind, items []scsItem, candidates map[loader.Sym]bool, carrier loader.Sym, attachSRODATA bool) {
	if len(items) < 2 || len(items) > scsMaxItems {
		return
	}
	var originalSize int64
	for _, item := range items {
		originalSize += int64(len(item.data))
	}
	if originalSize > scsMaxPackSize || !scsFitsMaterializationBudget(items) {
		return
	}

	data, offsets, maxAlign, relocs := buildSCSWithRelocs(items)
	// Avoid replacing the original symbols when the SCS does not reduce
	// payload size enough to cover one alignment boundary.
	if int64(len(data))+int64(maxAlign-1) >= originalSize {
		return
	}

	ldr := state.ctxt.loader
	if attachSRODATA {
		if carrier == 0 {
			return
		}
		for s := range candidates {
			if state.symType(s) == sym.SRODATA {
				state.setSymType(s, packType)
				ldr.SetCarrierSym(s, carrier)
				// External linkers may still need local aliases when
				// resolving object-file relocations. Internal linking can
				// omit these now that their addresses are carried by the blob.
				if !state.ctxt.IsExternal() {
					ldr.SetAttrNotInSymbolTable(s, true)
				}
			}
		}
	}

	// Remove original payloads from their emission lists. The original symbols
	// remain as addressable aliases into the packed blob.
	for _, sourceType := range sourceTypes {
		kept := state.data[sourceType][:0]
		for _, s := range state.data[sourceType] {
			if !candidates[s] {
				kept = append(kept, s)
			}
		}
		state.data[sourceType] = kept
	}

	// Use a unique static symbol rather than a version-zero name lookup. SCS
	// is an optional optimization and must not collide with user symbols.
	packed := ldr.MakeSymbolBuilder(name)
	packed.SetLocal(true)
	packed.SetType(packType)
	packed.SetSize(int64(len(data)))
	packed.SetData(data)
	packed.SetAlign(maxAlign)
	packed.SetNotInSymbolTable(true)
	ldr.SetAttrOnList(packed.Sym(), true)
	ldr.SetAttrReachable(packed.Sym(), true)

	if len(relocs) != 0 {
		blobRelocs := packed.AddRelocs(len(relocs))
		for i, reloc := range relocs {
			r := blobRelocs.At(i)
			typ := reloc.typ
			if reloc.weak {
				typ |= objabi.R_WEAK
			}
			r.SetType(typ)
			r.SetOff(reloc.off)
			r.SetSiz(reloc.size)
			r.SetAdd(reloc.add)
			r.SetSym(reloc.sym)
			ldr.SetRelocVariant(packed.Sym(), i, reloc.variant)
		}
	}

	if state.packedData == nil {
		state.packedData = make(map[sym.SymKind]loader.Sym)
	}
	if state.packedOffsets == nil {
		state.packedOffsets = make(map[sym.SymKind]map[loader.Sym]int64)
	}
	state.packedData[packType] = packed.Sym()
	state.packedOffsets[packType] = offsets
	if state.ctxt.packedOffsets == nil {
		state.ctxt.packedOffsets = make(map[loader.Sym]packedDataLocation)
	}
	for original, offset := range offsets {
		state.ctxt.packedOffsets[original] = packedDataLocation{blob: packed.Sym(), offset: offset}
	}

	if carrier != 0 {
		ldr.SetAttrReachable(carrier, true)
		foundCarrier := false
		for _, s := range state.data[packType] {
			if s == carrier {
				foundCarrier = true
				break
			}
		}
		if !foundCarrier {
			ldr.SetAttrOnList(carrier, true)
			state.data[packType] = append(state.data[packType], carrier)
		}
	}

	state.data[packType] = append(state.data[packType], packed.Sym())
}

// packReadOnlyData applies SCS independently to read-only data classes.
// Relocation-bearing SRODATA remains SRODATA until dynreloc has processed it;
// makeRelroForSharedLib subsequently moves the packed blob into RELRO.
func (state *dodataState) packReadOnlyData() {
	ldr := state.ctxt.loader

	// Keep collection bounded as well as the later overlap search: a binary
	// can contain many individually-small symbols whose combined contents
	// would be too expensive to snapshot for SCS.
	var stringSize, relocSize, gcSize int64
	var stringRelocs, relocRelocs, gcRelocs int
	var stringTooLarge, relocTooLarge, gcTooLarge bool
	addItem := func(items *[]scsItem, candidates map[loader.Sym]bool, s loader.Sym, total *int64, totalRelocs *int, tooLarge *bool) (scsItem, bool) {
		if *tooLarge {
			return scsItem{}, false
		}
		if len(*items) >= scsMaxItems {
			*tooLarge = true
			return scsItem{}, false
		}
		size := ldr.SymSize(s)
		if size <= 0 || size > scsMaxPackSize {
			return scsItem{}, false
		}
		if size > scsMaxPackSize-*total {
			*tooLarge = true
			return scsItem{}, false
		}
		relocCount := ldr.Relocs(s).Count()
		if relocCount > scsMaxRelocs-*totalRelocs {
			*tooLarge = true
			return scsItem{}, false
		}
		item, ok := state.makeSCSItem(s)
		if !ok || !scsRelocsPositionIndependent(item.relocs) {
			return scsItem{}, false
		}
		*total += int64(len(item.data))
		*totalRelocs += len(item.relocs)
		*items = append(*items, item)
		candidates[s] = true
		return item, true
	}

	// Strings and relocation-free SRODATA can share the normal .rodata pool.
	stringCarrier := CarrierSymByType[sym.SGOSTRING].Sym
	stringItems := make([]scsItem, 0, len(state.data[sym.SGOSTRING])+len(state.data[sym.SRODATA]))
	stringCandidates := make(map[loader.Sym]bool)
	relocItems := make([]scsItem, 0, len(state.data[sym.SRODATA]))
	relocCandidates := make(map[loader.Sym]bool)
	for _, s := range state.data[sym.SGOSTRING] {
		if s != stringCarrier && ldr.OuterSym(s) == stringCarrier && ldr.Relocs(s).Count() == 0 {
			addItem(&stringItems, stringCandidates, s, &stringSize, &stringRelocs, &stringTooLarge)
		}
	}
	for _, s := range state.data[sym.SRODATA] {
		if ldr.OuterSym(s) != 0 || ldr.SubSym(s) != 0 ||
			(!ldr.IsFileLocal(s) && !ldr.AttrLocal(s)) || ldr.IsFromAssembly(s) {
			continue
		}
		hasRelocs := ldr.Relocs(s).Count() != 0
		// The compiler marks static array initializers content-addressable.
		// Restrict this pool to arrays (including slice-literal backing stores);
		// private linker-generated strings are admitted separately.
		isArrayInit := ldr.IsContentAddressable(s) && state.isSCSArrayInitializer(s)
		if !isArrayInit && (hasRelocs || !state.isSCSLinkerString(s)) {
			continue
		}
		if hasRelocs {
			addItem(&relocItems, relocCandidates, s, &relocSize, &relocRelocs, &relocTooLarge)
		} else {
			addItem(&stringItems, stringCandidates, s, &stringSize, &stringRelocs, &stringTooLarge)
		}
	}
	if !stringTooLarge && stringCarrier != 0 {
		state.packSCSGroup(sym.SGOSTRING, "go:link.scsdata", []sym.SymKind{sym.SGOSTRING, sym.SRODATA},
			stringItems, stringCandidates, stringCarrier, true)
	}

	// Keep pointer-containing initializers in the SRODATA class while
	// dynreloc processes them. The RELRO classifier will move this one packed
	// symbol (and its relocated aliases) into SRODATARELRO afterwards.
	if !relocTooLarge {
		state.packSCSGroup(sym.SRODATA, "go:link.scsdata.reloc", []sym.SymKind{sym.SRODATA},
			relocItems, relocCandidates, 0, false)
	}

	// GC bitmap symbols are immutable and can benefit from ordinary
	// byte-level SCS. Keep a distinct pool so the runtime's GC-data section
	// accounting and type classification remain unchanged.
	gcCarrier := CarrierSymByType[sym.SGCBITS].Sym
	gcItems := make([]scsItem, 0, len(state.data[sym.SGCBITS]))
	gcCandidates := make(map[loader.Sym]bool)
	for _, s := range state.data[sym.SGCBITS] {
		if gcCarrier != 0 && s != gcCarrier && ldr.OuterSym(s) == gcCarrier &&
			!ldr.IsFromAssembly(s) && ldr.Relocs(s).Count() == 0 {
			addItem(&gcItems, gcCandidates, s, &gcSize, &gcRelocs, &gcTooLarge)
		}
	}
	if !gcTooLarge && gcCarrier != 0 {
		state.packSCSGroup(sym.SGCBITS, "go:link.scsdata.gcbits", []sym.SymKind{sym.SGCBITS},
			gcItems, gcCandidates, gcCarrier, false)
	}
}
