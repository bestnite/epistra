package domain

// Durable meta key prefixes shared by the owning services and the status API.
// These strings are part of the on-disk format and must stay stable.
const (
	OfflineArchiveStateMetaPrefix = "offline.archive.state."
	HeaderIndexStateMetaPrefix    = "header.index.state."
	SyncInitDueMetaPrefix         = "sync.initdue."
)

// OfflineArchiveStateMetaKey returns the durable archive state key for a mailbox.
func OfflineArchiveStateMetaKey(mailboxID string) string {
	return OfflineArchiveStateMetaPrefix + mailboxID
}

// HeaderIndexStateMetaKey returns the durable header index state key for a mailbox.
func HeaderIndexStateMetaKey(mailboxID string) string {
	return HeaderIndexStateMetaPrefix + mailboxID
}

// SyncInitDueMetaKey returns the durable initial sync due timestamp key for a mailbox.
func SyncInitDueMetaKey(mailboxID string) string {
	return SyncInitDueMetaPrefix + mailboxID
}

// ProgressMetaPrefixes returns the durable meta prefixes that status polling
// checks in one batch before reading per-mailbox progress.
func ProgressMetaPrefixes() []string {
	return []string{
		OfflineArchiveStateMetaPrefix,
		HeaderIndexStateMetaPrefix,
		SyncInitDueMetaPrefix,
	}
}
