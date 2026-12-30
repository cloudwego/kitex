//go:build proxyless

package remote

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestAppendStringPairsOwnedShared(t *testing.T) {
	ti := newTransInfo().(*transInfo)
	h := enableShared(ti, false)
	if got := h.AppendStringPairsOwned(nil); len(got) != 0 {
		t.Fatalf("empty pairs = %v, want empty", got)
	}
	h.SetString("RPC_TRANSIT_a", "2")
	h.SetString("empty", "")
	h.SetInt(3, "caller")
	h.SetString("plain", "1")

	pairs := h.AppendStringPairsOwned(nil)
	want := []string{"RPC_TRANSIT_a", "2", "empty", "", "plain", "1"}
	if !reflect.DeepEqual(pairs, want) {
		t.Fatalf("pairs = %v, want %v", pairs, want)
	}
	// The collected strings must survive an in-place block update.
	h.SetString("RPC_TRANSIT_a", "changed")
	if pairs[1] != "2" {
		t.Fatalf("collected value aliased the block: %q", pairs[1])
	}
	ti.zero()
	if pairs[0] != "RPC_TRANSIT_a" || pairs[1] != "2" || pairs[2] != "empty" || pairs[3] != "" || pairs[4] != "plain" {
		t.Fatalf("collected pairs changed after recycle: %v", pairs)
	}
}

func TestAppendStringPairsOwnedGrowAndLargeFallback(t *testing.T) {
	t.Run("grow_over_32_headers", func(t *testing.T) {
		ti := newTransInfo().(*transInfo)
		h := enableShared(ti, true)
		for i := 0; i < 36; i++ {
			h.SetString(fmt.Sprintf("k-%02d", i), fmt.Sprintf("v-%02d", i))
		}
		var small [16]string
		pairs := h.AppendStringPairsOwned(small[:0])
		if len(pairs) != 72 {
			t.Fatalf("len(pairs) = %d, want 72", len(pairs))
		}
		h.SetString("k-00", "overwritten")
		ti.zero()
		if pairs[0] != "k-00" || pairs[1] != "v-00" || pairs[70] != "k-35" || pairs[71] != "v-35" {
			t.Fatalf("unexpected pairs after reset: first=(%q,%q) last=(%q,%q)", pairs[0], pairs[1], pairs[70], pairs[71])
		}
	})

	t.Run("large_fallback_over_8k", func(t *testing.T) {
		ti := newTransInfo().(*transInfo)
		h := enableShared(ti, true)
		big := strings.Repeat("x", 5000)
		h.SetString("big-1", big)
		h.SetString("big-2", big)
		pairs := h.AppendStringPairsOwned(nil)
		if len(pairs) != 4 || pairs[1] != big || pairs[3] != big {
			t.Fatalf("unexpected large pairs: len=%d lens=(%d,%d)", len(pairs), len(pairs[1]), len(pairs[3]))
		}
		ti.zero()
		if len(pairs[1]) != 5000 || pairs[1][0] != 'x' {
			t.Fatalf("large pair corrupted after recycle")
		}
	})
}

func TestAppendStringPairsOwnedMap(t *testing.T) {
	ti := &transInfo{strInfo: map[string]string{"a": "1", "b": "2"}}
	pairs := AccessHeaders(ti).AppendStringPairsOwned(nil)
	got := map[string]string{}
	for i := 0; i < len(pairs); i += 2 {
		got[pairs[i]] = pairs[i+1]
	}
	want := map[string]string{"a": "1", "b": "2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pairs = %v, want %v", got, want)
	}
}

func TestSetStringPairs(t *testing.T) {
	t.Run("shared", func(t *testing.T) {
		ti := newTransInfo().(*transInfo)
		h := enableShared(ti, true)
		h.SetString("serv_level", "9")
		h.SetString("custom", "old")
		h.SetStringPairs([]string{
			"serv_level", "0",
			"scpu", "0",
			"s_scpu", "0",
			"custom", "first",
			"custom", "last",
			"rip", "10.0.0.1:8888",
			"dangling-odd",
		})
		for k, want := range map[string]string{
			"serv_level": "0",
			"scpu":       "0",
			"s_scpu":     "0",
			"custom":     "last",
			"rip":        "10.0.0.1:8888",
		} {
			if got := h.String(k); got != want {
				t.Fatalf("%s = %q, want %q", k, got, want)
			}
		}
		if _, ok := h.StringValue("dangling-odd"); ok {
			t.Fatal("dangling odd element should be ignored")
		}
	})

	t.Run("map_fallback", func(t *testing.T) {
		ti := &transInfo{}
		h := AccessHeaders(ti)
		h.SetStringPairs([]string{"a", "1", "b", "2", "a", "3", "odd"})
		if got := h.String("a"); got != "3" {
			t.Fatalf("a = %q, want 3", got)
		}
		if got := h.String("b"); got != "2" {
			t.Fatalf("b = %q, want 2", got)
		}
		if _, ok := h.StringValue("odd"); ok {
			t.Fatal("dangling odd element should be ignored")
		}
	})
}

func TestRangeStringBorrowed(t *testing.T) {
	prefixes := []string{"RPC_TRANSIT_", "RPC_PERSIST_"}

	t.Run("shared", func(t *testing.T) {
		ti := newTransInfo().(*transInfo)
		h := enableShared(ti, false)
		h.SetInt(3, "caller")
		h.SetString("RPC_TRANSIT_a", "1")
		h.SetString("plain", "skip")
		h.SetString("RPC_PERSIST_b", "2")
		h.SetString("RPC_TRANSIT_del", "gone")
		h.DeleteString("RPC_TRANSIT_del")

		var all []string
		h.RangeStringBorrowed(func(k, v string) bool {
			all = append(all, k+"="+v)
			return true
		})
		wantAll := []string{"RPC_TRANSIT_a=1", "plain=skip", "RPC_PERSIST_b=2"}
		if !reflect.DeepEqual(all, wantAll) {
			t.Fatalf("RangeStringBorrowed = %v, want %v", all, wantAll)
		}

		var stopped int
		h.RangeStringBorrowed(func(k, v string) bool {
			stopped++
			return false
		})
		if stopped != 1 {
			t.Fatalf("RangeStringBorrowed early stop count = %d, want 1", stopped)
		}

		var pref []string
		h.RangeStringPrefixBorrowed(prefixes, func(k, v string) bool {
			pref = append(pref, k+"="+v)
			return true
		})
		wantPref := []string{"RPC_TRANSIT_a=1", "RPC_PERSIST_b=2"}
		if !reflect.DeepEqual(pref, wantPref) {
			t.Fatalf("RangeStringPrefixBorrowed = %v, want %v", pref, wantPref)
		}

		if allocs := testing.AllocsPerRun(50, func() {
			count := 0
			h.RangeStringBorrowed(func(k, v string) bool {
				count += len(k) + len(v)
				return true
			})
			if count == 0 {
				t.Fatal("empty range")
			}
		}); allocs != 0 {
			t.Fatalf("RangeStringBorrowed allocated %.2f times, want 0", allocs)
		}

		if allocs := testing.AllocsPerRun(50, func() {
			count := 0
			h.RangeStringPrefixBorrowed(prefixes, func(k, v string) bool {
				count += len(k) + len(v)
				return true
			})
			if count == 0 {
				t.Fatal("empty prefix range")
			}
		}); allocs != 0 {
			t.Fatalf("RangeStringPrefixBorrowed allocated %.2f times, want 0", allocs)
		}
	})

	t.Run("map_fallback", func(t *testing.T) {
		ti := &transInfo{strInfo: map[string]string{
			"RPC_TRANSIT_a": "1",
			"RPC_PERSIST_b": "2",
			"plain":         "3",
		}}
		h := AccessHeaders(ti)
		gotAll := map[string]string{}
		h.RangeStringBorrowed(func(k, v string) bool {
			gotAll[k] = v
			return true
		})
		if !reflect.DeepEqual(gotAll, ti.strInfo) {
			t.Fatalf("map RangeStringBorrowed = %v, want %v", gotAll, ti.strInfo)
		}

		gotPref := map[string]string{}
		h.RangeStringPrefixBorrowed(prefixes, func(k, v string) bool {
			gotPref[k] = v
			return true
		})
		wantPref := map[string]string{"RPC_TRANSIT_a": "1", "RPC_PERSIST_b": "2"}
		if !reflect.DeepEqual(gotPref, wantPref) {
			t.Fatalf("map RangeStringPrefixBorrowed = %v, want %v", gotPref, wantPref)
		}
	})
}
