package growth

// HangulRatio exposes hangulRatio to the external tests.
var HangulRatio = hangulRatio

// SetNewID makes g name new nodes with newID (deterministic ids for the
// parity scenario).
func SetNewID(g *Grower, newID func() string) { g.newID = newID }
