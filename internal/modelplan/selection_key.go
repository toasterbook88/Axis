package modelplan

// SelectionKey recomputes the candidate key of a plan's selection: the
// fingerprint of its resolved node, device, artifact, engine and full typed
// launch profile, without the receipt and observed-name fields the planner
// adds afterwards. A consumer compares it with the matching candidate's Key
// so that a selection edited after planning cannot reuse the qualification
// measured for a different launch configuration.
func SelectionKey(s EngineSelection) (string, error) {
	s.ReceiptID, s.ReceiptDigest, s.Node = "", "", ""
	return intentFingerprint(s)
}
