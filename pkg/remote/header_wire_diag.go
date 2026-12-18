package remote

import (
	"os"
	"sync/atomic"
)

var wireHeaderDiagEnabled = os.Getenv("KITEX_TTHEADER_WIRE_DIAG") == "1"
var wireHeaderStats struct {
	shortKeyMisses                                             atomic.Uint64
	callerReads, callerBytes, callerHits, callerHitBytes       atomic.Uint64
	infoBytes, blocks, maps, tooLarge, tooMany, replay, filled atomic.Uint64
	wireOwnedBytes                                             atomic.Uint64
	pairs, small, medium, large                                atomic.Uint64
	lookupHits, lookupMisses, lookupEntries                    atomic.Uint64
}

// WireHeaderDiagnostics reports cumulative attempts in the bounded block
// decoder. Headers rejected by the outer protocol parser never reach it.
func WireHeaderDiagnostics() map[string]uint64 {
	if !wireHeaderDiagEnabled {
		return nil
	}
	return map[string]uint64{
		"short_key_scans_avoided": wireHeaderStats.shortKeyMisses.Load(),
		"length_lookup_hits":      wireHeaderStats.lookupHits.Load(), "length_lookup_misses": wireHeaderStats.lookupMisses.Load(),
		"length_lookup_entries": wireHeaderStats.lookupEntries.Load(),
		"caller_reads":          wireHeaderStats.callerReads.Load(), "caller_bytes": wireHeaderStats.callerBytes.Load(),
		"caller_hits": wireHeaderStats.callerHits.Load(), "caller_hit_bytes": wireHeaderStats.callerHitBytes.Load(),
		"info_bytes":         wireHeaderStats.infoBytes.Load(),
		"wire_owned_bytes":   wireHeaderStats.wireOwnedBytes.Load(),
		"filled_from_reader": wireHeaderStats.filled.Load(),
		"block":              wireHeaderStats.blocks.Load(), "map": wireHeaderStats.maps.Load(),
		"over_8k": wireHeaderStats.tooLarge.Load(), "over_64_pairs": wireHeaderStats.tooMany.Load(),
		"other_replay": wireHeaderStats.replay.Load(), "accepted_pairs": wireHeaderStats.pairs.Load(),
		"accepted_0_to_8_pairs":   wireHeaderStats.small.Load(),
		"accepted_9_to_32_pairs":  wireHeaderStats.medium.Load(),
		"accepted_33_to_64_pairs": wireHeaderStats.large.Load(),
	}
}

func recordWireHeader(pairs int, materialized bool) {
	if materialized {
		wireHeaderStats.maps.Add(1)
	} else {
		wireHeaderStats.blocks.Add(1)
	}
	wireHeaderStats.pairs.Add(uint64(pairs))
	switch {
	case pairs <= 8:
		wireHeaderStats.small.Add(1)
	case pairs <= 32:
		wireHeaderStats.medium.Add(1)
	default:
		wireHeaderStats.large.Add(1)
	}
}
