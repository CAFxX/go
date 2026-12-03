// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package ld

import (
	"bytes"
	"testing"

	"cmd/internal/objabi"
	"cmd/link/internal/loader"
	"cmd/link/internal/sym"
)

func TestBuildSCSOverlapAndContainment(t *testing.T) {
	items := []scsItem{
		{sym: loader.Sym(1), name: "base", data: []byte("abcdefghi"), align: 1},
		{sym: loader.Sym(2), name: "overlap", data: []byte("ghijkl"), align: 1},
		{sym: loader.Sym(3), name: "inside", data: []byte("defg"), align: 1},
		{sym: loader.Sym(4), name: "duplicate", data: []byte("defg"), align: 1},
	}

	got, offsets, _ := buildSCS(items)
	if string(got) != "abcdefghijkl" {
		t.Fatalf("buildSCS() = %q, want %q", got, "abcdefghijkl")
	}
	for _, item := range items {
		off := offsets[item.sym]
		if off < 0 || off+int64(len(item.data)) > int64(len(got)) {
			t.Fatalf("%q has out-of-range offset %d", item.name, off)
		}
		if !bytes.Equal(got[off:off+int64(len(item.data))], item.data) {
			t.Fatalf("%q not preserved at offset %d in %q", item.name, off, got)
		}
	}
	if offsets[loader.Sym(3)] != offsets[loader.Sym(4)] {
		t.Fatalf("contained duplicates have different offsets: %d and %d", offsets[loader.Sym(3)], offsets[loader.Sym(4)])
	}
}

func TestBuildSCSFindsOverlapsWithLargeInputSet(t *testing.T) {
	items := make([]scsItem, 2500)
	items[0] = scsItem{sym: loader.Sym(1), name: "suffix", data: []byte("abc"), align: 1}
	items[1] = scsItem{sym: loader.Sym(2), name: "prefix", data: []byte("zab"), align: 1}

	order := scsOrder(items)
	if len(order) != len(items) {
		t.Fatalf("scsOrder() returned %d items, want %d", len(order), len(items))
	}
	if order[0] != 1 || order[1] != 0 {
		t.Fatalf("scsOrder() did not retain the best overlap in a large input set: first entries %v", order[:2])
	}
}

func TestBuildSCSContainmentAccountsForContainerAlignment(t *testing.T) {
	items := []scsItem{
		{sym: loader.Sym(1), name: "prefix", data: []byte("ax"), align: 1},
		{sym: loader.Sym(2), name: "container", data: []byte("xAAAabc"), align: 1},
		{sym: loader.Sym(3), name: "child", data: []byte("abc"), align: 4},
	}
	got, offsets, _ := buildSCS(items)
	if offsets[loader.Sym(3)] != 8 || offsets[loader.Sym(3)]%4 != 0 {
		t.Fatalf("contained child offset = %d, want aligned offset 8", offsets[loader.Sym(3)])
	}
	if !bytes.Equal(got[8:], []byte("abc")) {
		t.Fatalf("child bytes at offset 8 = %q, want %q (whole blob %q)", got[8:], []byte("abc"), got)
	}
}

func TestBuildSCSContainmentHonorsAlignment(t *testing.T) {
	items := []scsItem{
		{sym: loader.Sym(1), name: "container", data: []byte("xabcdefgh"), align: 1},
		{sym: loader.Sym(2), name: "unaligned child", data: []byte("abc"), align: 4},
	}
	got, offsets, _ := buildSCS(items)
	if offsets[loader.Sym(2)] != 12 {
		t.Fatalf("unaligned contained item offset = %d, want 12", offsets[loader.Sym(2)])
	}
	if len(got) != 15 || !bytes.Equal(got[12:], []byte("abc")) {
		t.Fatalf("buildSCS() = %q, want aligned copy at offset 12", got)
	}
}

func TestBuildSCSFindsReverseOverlapOrder(t *testing.T) {
	items := []scsItem{
		{sym: loader.Sym(1), name: "suffix", data: []byte("abc"), align: 1},
		{sym: loader.Sym(2), name: "prefix", data: []byte("zab"), align: 1},
	}
	got, offsets, _ := buildSCS(items)
	if string(got) != "zabc" {
		t.Fatalf("buildSCS() = %q, want %q", got, "zabc")
	}
	for _, item := range items {
		off := offsets[item.sym]
		if !bytes.Equal(got[off:off+int64(len(item.data))], item.data) {
			t.Fatalf("%q not preserved at offset %d in %q", item.name, off, got)
		}
	}
}

func TestBuildSCSAvoidsOverlapCycles(t *testing.T) {
	items := []scsItem{
		{sym: loader.Sym(1), name: "a", data: []byte("abc"), align: 1},
		{sym: loader.Sym(2), name: "b", data: []byte("bca"), align: 1},
		{sym: loader.Sym(3), name: "c", data: []byte("cab"), align: 1},
	}
	got, offsets, _ := buildSCS(items)
	for _, item := range items {
		off := offsets[item.sym]
		if off < 0 || off+int64(len(item.data)) > int64(len(got)) ||
			!bytes.Equal(got[off:off+int64(len(item.data))], item.data) {
			t.Fatalf("%q not preserved at offset %d in %q", item.name, off, got)
		}
	}
	if len(got) > 5 {
		t.Fatalf("buildSCS() = %q (length %d), want at most 5 bytes", got, len(got))
	}
}

func TestBuildSCSHonorsAlignment(t *testing.T) {
	tests := []struct {
		name  string
		items []scsItem
	}{
		{
			name: "unaligned overlap is rejected",
			items: []scsItem{
				{sym: loader.Sym(1), name: "base", data: []byte("abcdefgh"), align: 1},
				{sym: loader.Sym(2), name: "next", data: []byte("fghXYZ"), align: 4},
			},
		},
		{
			name: "aligned overlap is retained",
			items: []scsItem{
				{sym: loader.Sym(1), name: "base", data: []byte("abcdefghDEFG"), align: 1},
				{sym: loader.Sym(2), name: "next", data: []byte("DEFGxyz"), align: 4},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, offsets, maxAlign := buildSCS(tt.items)
			for _, item := range tt.items {
				off := offsets[item.sym]
				align := int64(item.align)
				if off%align != 0 {
					t.Fatalf("%q offset %d is not aligned to %d", item.name, off, align)
				}
				if !bytes.Equal(got[off:off+int64(len(item.data))], item.data) {
					t.Fatalf("%q not preserved at offset %d in %q", item.name, off, got)
				}
			}
			if maxAlign != 4 {
				t.Fatalf("max alignment = %d, want 4", maxAlign)
			}
			switch tt.name {
			case "unaligned overlap is rejected":
				if offsets[loader.Sym(2)] != 8 {
					t.Fatalf("unaligned-overlap item offset = %d, want 8", offsets[loader.Sym(2)])
				}
			case "aligned overlap is retained":
				if offsets[loader.Sym(2)] != 8 || string(got) != "abcdefghDEFGxyz" {
					t.Fatalf("aligned overlap not retained: offset %d, data %q", offsets[loader.Sym(2)], got)
				}
			}
		})
	}
}

func TestBuildSCSDenseInputIsDeterministic(t *testing.T) {
	first := []scsItem{
		{sym: loader.Sym(1), name: "a", data: []byte("one-two-three"), align: 1},
		{sym: loader.Sym(2), name: "b", data: []byte("three-four"), align: 1},
		{sym: loader.Sym(3), name: "c", data: []byte("four-five"), align: 1},
	}
	second := []scsItem{first[2], first[0], first[1]}

	got1, offsets1, _ := buildSCS(first)
	got2, offsets2, _ := buildSCS(second)
	if !bytes.Equal(got1, got2) {
		t.Fatalf("buildSCS() depends on input order: %q != %q", got1, got2)
	}
	for s, off := range offsets1 {
		if offsets2[s] != off {
			t.Fatalf("offset for symbol %d depends on input order: %d != %d", s, offsets2[s], off)
		}
	}
}

func TestBuildSCSPreservesEmptyItems(t *testing.T) {
	items := []scsItem{
		{sym: loader.Sym(1), name: "empty", data: nil, align: 1},
		{sym: loader.Sym(2), name: "value", data: []byte("value"), align: 1},
	}
	got, offsets, _ := buildSCS(items)
	if string(got) != "value" {
		t.Fatalf("buildSCS() = %q, want %q", got, "value")
	}
	if offsets[loader.Sym(1)] != 0 {
		t.Fatalf("empty item offset = %d, want 0", offsets[loader.Sym(1)])
	}
}


func TestBuildSCSRelocationAwareOverlap(t *testing.T) {
	items := []scsItem{
		{
			sym: loader.Sym(1), name: "left", data: []byte("AA??"), align: 1,
			relocs: []scsReloc{{off: 2, size: 2, typ: objabi.R_ADDR, add: 8, sym: loader.Sym(9), weak: true, variant: sym.RV_POWER_LO}},
		},
		{
			sym: loader.Sym(2), name: "right", data: []byte("??BB"), align: 1,
			relocs: []scsReloc{{off: 0, size: 2, typ: objabi.R_ADDR, add: 8, sym: loader.Sym(9), weak: true, variant: sym.RV_POWER_LO}},
		},
	}
	got, offsets, _, relocs := buildSCSWithRelocs(items)
	if string(got) != "AA??BB" {
		t.Fatalf("buildSCSWithRelocs() = %q, want %q", got, "AA??BB")
	}
	if offsets[loader.Sym(2)] != 2 {
		t.Fatalf("right offset = %d, want 2", offsets[loader.Sym(2)])
	}
	if len(relocs) != 1 || relocs[0].off != 2 || relocs[0].sym != loader.Sym(9) ||
		relocs[0].add != 8 || !relocs[0].weak || relocs[0].variant != sym.RV_POWER_LO {
		t.Fatalf("packed relocations = %+v, want the original relocation metadata at offset 2", relocs)
	}
}

func TestBuildSCSRejectsDifferentRelocationExpressions(t *testing.T) {
	tests := []struct {
		name string
		a, b scsReloc
	}{
		{
			name: "different target",
			a:    scsReloc{off: 2, size: 2, typ: objabi.R_ADDR, sym: loader.Sym(9)},
			b:    scsReloc{off: 0, size: 2, typ: objabi.R_ADDR, sym: loader.Sym(10)},
		},
		{
			name: "different addend",
			a:    scsReloc{off: 2, size: 2, typ: objabi.R_ADDR, add: 1, sym: loader.Sym(9)},
			b:    scsReloc{off: 0, size: 2, typ: objabi.R_ADDR, add: 2, sym: loader.Sym(9)},
		},
		{
			name: "different relocation type",
			a:    scsReloc{off: 2, size: 2, typ: objabi.R_ADDR, sym: loader.Sym(9)},
			b:    scsReloc{off: 0, size: 2, typ: objabi.R_PCREL, sym: loader.Sym(9)},
		},
		{
			name: "different width",
			a:    scsReloc{off: 2, size: 2, typ: objabi.R_ADDR, sym: loader.Sym(9)},
			b:    scsReloc{off: 0, size: 1, typ: objabi.R_ADDR, sym: loader.Sym(9)},
		},
		{
			name: "weak flag",
			a:    scsReloc{off: 2, size: 2, typ: objabi.R_ADDR, sym: loader.Sym(9)},
			b:    scsReloc{off: 0, size: 2, typ: objabi.R_ADDR, weak: true, sym: loader.Sym(9)},
		},
		{
			name: "relocation variant",
			a:    scsReloc{off: 2, size: 2, typ: objabi.R_ADDR, sym: loader.Sym(9), variant: sym.RelocVariant(1)},
			b:    scsReloc{off: 0, size: 2, typ: objabi.R_ADDR, sym: loader.Sym(9), variant: sym.RelocVariant(2)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			items := []scsItem{
				{sym: loader.Sym(1), name: "left", data: []byte("AA??"), align: 1, relocs: []scsReloc{tt.a}},
				{sym: loader.Sym(2), name: "right", data: []byte("??BB"), align: 1, relocs: []scsReloc{tt.b}},
			}
			got, offsets, _, relocs := buildSCSWithRelocs(items)
			if len(got) != 8 || offsets[loader.Sym(2)] == 2 {
				t.Fatalf("different relocation expressions were overlapped: data=%q offsets=%v", got, offsets)
			}
			if len(relocs) != 2 {
				t.Fatalf("packed relocations = %d, want 2", len(relocs))
			}
		})
	}
}

func TestBuildSCSRejectsPartialRelocationOverlap(t *testing.T) {
	items := []scsItem{
		{
			sym: loader.Sym(1), name: "left", data: []byte("ABCD"), align: 1,
			relocs: []scsReloc{{off: 1, size: 2, typ: objabi.R_ADDR, sym: loader.Sym(9)}},
		},
		{
			sym: loader.Sym(2), name: "right", data: []byte("CDXY"), align: 1,
			relocs: []scsReloc{{off: 0, size: 1, typ: objabi.R_ADDR, sym: loader.Sym(9)}},
		},
	}
	got, _, _, _ := buildSCSWithRelocs(items)
	if len(got) != 8 {
		t.Fatalf("partially overlapping relocation fields were combined: %q", got)
	}
}

func TestBuildSCSRelocationAwareContainment(t *testing.T) {
	base := []scsItem{
		{
			sym: loader.Sym(1), name: "container", data: []byte("AA??BB"), align: 1,
			relocs: []scsReloc{{off: 2, size: 2, typ: objabi.R_ADDR, sym: loader.Sym(9)}},
		},
		{
			sym: loader.Sym(2), name: "contained", data: []byte("??"), align: 1,
			relocs: []scsReloc{{off: 0, size: 2, typ: objabi.R_ADDR, sym: loader.Sym(9)}},
		},
	}
	got, offsets, _, relocs := buildSCSWithRelocs(base)
	if len(got) != 6 || offsets[loader.Sym(2)] != 2 || len(relocs) != 1 {
		t.Fatalf("matching relocation containment failed: data=%q offsets=%v relocs=%+v", got, offsets, relocs)
	}

	base[1].relocs[0].sym = loader.Sym(10)
	got, offsets, _, relocs = buildSCSWithRelocs(base)
	if len(got) != 8 || offsets[loader.Sym(2)] == 2 || len(relocs) != 2 {
		t.Fatalf("different relocation containment was accepted: data=%q offsets=%v relocs=%+v", got, offsets, relocs)
	}
}


func TestBuildSCSMatchesMarkerRelocationsAtOverlapBoundary(t *testing.T) {
	items := []scsItem{
		{
			sym: loader.Sym(1), name: "left", data: []byte("AB??"), align: 1,
			relocs: []scsReloc{{off: 4, typ: objabi.R_USEFIELD, sym: loader.Sym(9)}},
		},
		{
			sym: loader.Sym(2), name: "right", data: []byte("??CD"), align: 1,
			relocs: []scsReloc{{off: 2, typ: objabi.R_USEFIELD, sym: loader.Sym(9)}},
		},
	}
	got, offsets, _, relocs := buildSCSWithRelocs(items)
	if string(got) != "AB??CD" || offsets[loader.Sym(2)] != 2 || len(relocs) != 1 {
		t.Fatalf("matching boundary markers were not deduplicated: data=%q offsets=%v relocs=%+v", got, offsets, relocs)
	}

	items[1].relocs[0].sym = loader.Sym(10)
	got, offsets, _, relocs = buildSCSWithRelocs(items)
	if len(got) != 8 || offsets[loader.Sym(2)] == 2 || len(relocs) != 2 {
		t.Fatalf("different boundary markers were overlapped: data=%q offsets=%v relocs=%+v", got, offsets, relocs)
	}
}


func TestIsSCSLinkerString(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{name: "package -X backing", want: false},
		{name: "pkg.var.str", want: true},
		{name: "go:link.thispluginpath", want: true},
		{name: "go:link.thismodulename", want: true},
		{name: "go:link.pkgname.0", want: true},
		{name: "go:link.pkglinkhash.0", want: true},
		{name: "go:link.libname.0", want: true},
		{name: "go:link.linkhash.0", want: true},
		{name: "go:link.abihashbytes", want: false},
		{name: "go:link.pkghash.example", want: false},
		{name: "not-a-string.strange", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isSCSLinkerString(tt.name); got != tt.want {
				t.Fatalf("isSCSLinkerString(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}


func TestSCSMaterializationBudget(t *testing.T) {
	if !scsFitsMaterializationBudget([]scsItem{
		{data: []byte("first"), align: 8},
		{data: []byte("second"), align: 16},
	}) {
		t.Fatal("small aligned input unexpectedly exceeds materialization budget")
	}
	if scsFitsMaterializationBudget([]scsItem{
		{data: []byte("first"), align: 16 << 20},
		{data: []byte("second"), align: 16 << 20},
	}) {
		t.Fatal("large worst-case alignment padding unexpectedly fits materialization budget")
	}
}


func TestSCSRelocsPositionIndependent(t *testing.T) {
	if !scsRelocsPositionIndependent([]scsReloc{
		{off: 0, size: 8, typ: objabi.R_ADDR, sym: loader.Sym(1)},
		{off: 8, size: 0, typ: objabi.R_USEFIELD, sym: loader.Sym(2)},
	}) {
		t.Fatal("absolute address relocation with informational marker was rejected")
	}
	for _, typ := range []objabi.RelocType{objabi.R_PCREL, objabi.R_CALL, objabi.R_PCRELDBL} {
		if scsRelocsPositionIndependent([]scsReloc{
			{off: 0, size: 4, typ: typ, sym: loader.Sym(1)},
		}) {
			t.Errorf("place-dependent relocation %s was accepted", typ)
		}
	}
}
