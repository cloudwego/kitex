package transmeta

import "github.com/cloudwego/kitex/pkg/remote"

func writeClientIntHeadersTo(msg remote.Message) {
	headers := remote.Headers(msg)
	if headers.SharedFields() {
		var local [8]remote.IntHeaderPair
		pairs := local[:0]
		writeClientIntHeaders(msg, func(id uint16, value string) {
			pairs = append(pairs, remote.IntHeaderPair{ID: id, Value: value})
		})
		headers.SetIntPairs(pairs)
		return
	}
	hd := make(map[uint16]string, 5)
	writeClientIntHeaders(msg, func(k uint16, v string) { hd[k] = v })
	msg.TransInfo().PutTransIntInfo(hd)
}
