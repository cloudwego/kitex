package remote

// VerifiedTTHeader is implemented by a ByteBuffer whose transport already
// validated the fixed 14 B TTHeader prefix (outer length, magic, flags, seqID
// and header-info size). The decoder consumes that prefix once and parses only
// the variable header-info section.
//
// The prefix is only valid for the current frame and read position. If the
// buffer has already been advanced, ok must be false and the caller falls back
// to the ordinary decode path.
type VerifiedTTHeader interface {
	VerifiedTTHeader() (headerInfoSize int, flags uint16, seqID int32, totalLen int, ok bool)
	ConsumeVerifiedPrefix() error
}
