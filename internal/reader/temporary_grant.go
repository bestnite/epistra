package reader

// HasTemporaryGrant reports whether sessionID currently holds any one-time
// remote-content grant for messageID, even when no site in the viewer is
// currently marked as granted (for example when the message is now junk or
// phishing). Callers use this to decide whether the grant still needs revoking.
func (s *Service) HasTemporaryGrant(sessionID, messageID string) bool {
	if s == nil || sessionID == "" || messageID == "" {
		return false
	}
	return len(s.snapshotGrants(sessionID, messageID)) > 0
}
