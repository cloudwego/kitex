package remote

import (
	"os"
	"strings"
)

// Environment switches owned by the response-encode and header diagnostics
// paths. Keep these reads here so the codec and diagnostics share one parser.
const (
	EnvFastMarshalDirect = "KITEX_FAST_MARSHAL_DIRECT"
	EnvTTHeaderWireDiag  = "KITEX_TTHEADER_WIRE_DIAG"
)

// FastMarshalDirectEnabled reports whether the direct response encode path is
// enabled. It defaults to true; KITEX_FAST_MARSHAL_DIRECT=0 explicitly selects
// the exact BLength path for diagnosis.
func FastMarshalDirectEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvFastMarshalDirect))) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

// TTHeaderWireDiagEnabled reports whether the bounded TTHeader block decoder
// records its diagnostic counters.
func TTHeaderWireDiagEnabled() bool {
	return os.Getenv(EnvTTHeaderWireDiag) == "1"
}
