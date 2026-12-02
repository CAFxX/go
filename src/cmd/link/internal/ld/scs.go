// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package ld

import (
	"bytes"
	"index/suffixarray"
	"sort"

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

// scsMaxPairwiseWindow bounds the number of nearby candidates considered
// on either side of an item when building the overlap graph.
const scsMaxPairwiseWindow = 64

// scsMaxEdgesPerItem bounds the overlap graph size. Keeping a few alternatives
// per source is enough for the greedy path construction while avoiding a dense
// graph for inputs with many repeated prefixes.
const scsMaxEdgesPerItem = 8

type scsItem struct {
	sym   loader.Sym
	name  string
	data  []byte
	align int32
}

type scsEdge struct {
	from, to int
	overlap  int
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
	items = append([]scsItem(nil), items...)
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
	data, offsets := materializeSCS(independent, order)
	for i, container := range containers {
		if container >= 0 {
			offsets[items[i].sym] = offsets[items[container].sym] + int64(innerOffsets[i])
		}
	}
	return data, offsets, maxAlign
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
			overlap, nextPrefix := suffixPrefixOverlap(items[i].data, items[j].data, 1, prefix)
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
func materializeSCS(items []scsItem, order []int) ([]byte, map[loader.Sym]int64) {
	offsets := make(map[loader.Sym]int64, len(items))
	var data []byte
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

		overlap, nextPrefix := suffixPrefixOverlap(data, item.data, align, prefix)
		prefix = nextPrefix
		if overlap == 0 {
			padding := (align - len(data)%align) % align
			if padding != 0 {
				data = append(data, make([]byte, padding)...)
			}
			offsets[item.sym] = int64(len(data))
			data = append(data, item.data...)
			continue
		}

		offsets[item.sym] = int64(len(data) - overlap)
		data = append(data, item.data[overlap:]...)
	}

	return data, offsets
}

// suffixPrefixOverlap returns the longest suffix of dst that is also a
// prefix of src, constrained so the corresponding src start is aligned.
// prefix is reused between calls to avoid one allocation per comparison.
func suffixPrefixOverlap(dst, src []byte, align int, prefix []int) (int, []int) {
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
		if (dstLen-j)%align == 0 {
			return j, prefix
		}
		j = prefix[j-1]
	}
	return 0, prefix
}

// packReadOnlyData replaces eligible immutable byte symbols with one
// SCS-packed blob. Writable data (including []byte and mutable array
// initializers) is intentionally excluded: overlapping those objects would
// introduce observable aliasing.
func (state *dodataState) packReadOnlyData() {
	ldr := state.ctxt.loader
	carrier := CarrierSymByType[sym.SGOSTRING].Sym
	if carrier == 0 {
		return
	}

	const packedDataName = "go:link.scsdata"
	if existing := ldr.Lookup(packedDataName, 0); existing != 0 && ldr.SymType(existing) != sym.Sxxx {
		state.ctxt.Errorf(existing, "duplicate symbol name for linker SCS data: %s", packedDataName)
		return
	}

	items := make([]scsItem, 0, len(state.data[sym.SGOSTRING])+len(state.data[sym.SRODATA]))
	candidates := make(map[loader.Sym]bool)
	var originalSize int64
	add := func(s loader.Sym) bool {
		size := ldr.SymSize(s)
		if size <= 0 || size > cutoff || ldr.Relocs(s).Count() != 0 {
			return false
		}
		data := ldr.Data(s)
		if len(data) == 0 || int64(len(data)) != size {
			return false
		}
		align := symalign(ldr, s)
		if align < 1 {
			align = 1
		}
		items = append(items, scsItem{
			sym:   s,
			name:  ldr.SymName(s),
			data:  data,
			align: align,
		})
		candidates[s] = true
		originalSize += int64(len(data))
		return true
	}

	// All compiler-emitted string symbols are already children of the
	// go:string.* carrier. Their data is immutable and has no relocations.
	for _, s := range state.data[sym.SGOSTRING] {
		if s != carrier && ldr.OuterSym(s) == carrier {
			add(s)
		}
	}

	// Also consider local, relocation-free SRODATA. These include
	// read-only array initializers and linker-created strings. Keep assembly
	// symbols out of the pool, and never absorb externally visible or
	// writable symbols into the string carrier.
	for _, s := range state.data[sym.SRODATA] {
		if ldr.OuterSym(s) == 0 && ldr.SubSym(s) == 0 &&
			(ldr.IsFileLocal(s) || ldr.AttrLocal(s)) && !ldr.IsFromAssembly(s) {
			add(s)
		}
	}

	if len(items) < 2 || originalSize > cutoff {
		return
	}
	data, offsets, maxAlign := buildSCS(items)
	// Avoid replacing the original symbols when the SCS does not reduce
	// payload size enough to cover one alignment boundary.
	if int64(len(data))+int64(maxAlign-1) >= originalSize {
		return
	}

	// Only mutate the symbol lists after confirming that packing is useful.
	keptStrings := state.data[sym.SGOSTRING][:0]
	for _, s := range state.data[sym.SGOSTRING] {
		if !candidates[s] {
			keptStrings = append(keptStrings, s)
		}
	}
	state.data[sym.SGOSTRING] = keptStrings

	keptROData := state.data[sym.SRODATA][:0]
	for _, s := range state.data[sym.SRODATA] {
		if candidates[s] {
			state.setSymType(s, sym.SGOSTRING)
			ldr.SetCarrierSym(s, carrier)
			ldr.SetAttrNotInSymbolTable(s, true)
			continue
		}
		keptROData = append(keptROData, s)
	}
	state.data[sym.SRODATA] = keptROData

	packed := ldr.CreateSymForUpdate(packedDataName, 0)
	packed.SetLocal(true)
	packed.SetType(sym.SGOSTRING)
	packed.SetSize(int64(len(data)))
	packed.SetData(data)
	packed.SetAlign(maxAlign)
	ldr.SetAttrNotInSymbolTable(packed.Sym(), true)
	ldr.SetAttrReachable(packed.Sym(), true)
	ldr.SetAttrOnList(packed.Sym(), true)

	// The carrier may not have been reachable before read-only arrays were
	// attached to it (for example, in a binary with no string literals).
	ldr.SetAttrReachable(carrier, true)
	foundCarrier := false
	for _, s := range state.data[sym.SGOSTRING] {
		if s == carrier {
			foundCarrier = true
			break
		}
	}
	if !foundCarrier {
		ldr.SetAttrOnList(carrier, true)
		state.data[sym.SGOSTRING] = append(state.data[sym.SGOSTRING], carrier)
	}

	state.data[sym.SGOSTRING] = append(state.data[sym.SGOSTRING], packed.Sym())
	state.packedData = packed.Sym()
	state.packedOffsets = offsets
	state.ctxt.packedData = packed.Sym()
	state.ctxt.packedOffsets = offsets
}
