// Package settings defines the typed, inheritable preference registry and the
// service that resolves built-in default -> global -> mailbox values.
package settings

// Setting keys. Every key in this file must appear in the registry with a
// scope, type, default and validator; the web UI renders controls from the
// registry.
const (
	KeyLanguage                = "appearance.language"
	KeyTheme                   = "appearance.theme"
	KeyDensity                 = "appearance.density"
	KeyLayout                  = "appearance.layout"
	KeyPageSize                = "appearance.pageSize"
	KeyDateFormat              = "appearance.dateFormat"
	KeyRelativeDates           = "appearance.relativeDates"
	KeyTimeZone                = "appearance.timeZone"
	KeySyncInterval            = "sync.intervalMinutes"
	KeyScanOverlap             = "sync.scanOverlapMinutes"
	KeyReconcileEvery          = "sync.reconcileIntervalMinutes"
	KeyPrefetchNewBodies       = "sync.prefetchNewBodies"
	KeyHeaderIndex             = "sync.headerIndexMinutes"
	KeyReadingMode             = "reading.mode"
	KeyMarkReadDelay           = "reading.markReadDelaySeconds"
	KeyMarkReadPolicy          = "reading.markReadPolicy"
	KeyRemoteDefault           = "privacy.remoteDefault"
	KeyWarnLinks               = "privacy.warnSuspiciousLinks"
	KeyAskExternal             = "privacy.askBeforeExternalLinks"
	KeyReceiptPolicy           = "privacy.receiptPolicy"
	KeyPrivacyExceptions       = "privacy.exceptions"
	KeyShowUnsubscribe         = "reader.showUnsubscribe"
	KeyShowCodeCopy            = "reader.showCodeCopy"
	KeyShowSenderActions       = "reader.showSenderActions"
	KeyShowSummaryAction       = "reader.showSummaryAction"
	KeyOneClickEnabled         = "reader.oneClickUnsubscribe"
	KeyCodeDetection           = "reader.codeDetection"
	KeyComposeMode             = "compose.mode"
	KeyQuoteReplies            = "compose.quoteReplies"
	KeyAutosaveDelay           = "compose.autosaveDelaySeconds"
	KeySignature               = "compose.signature"
	KeyDefaultMailbox          = "compose.defaultMailboxId"
	KeyNotifyEnabled           = "notifications.enabled"
	KeyNotifyUnreadOnly        = "notifications.unreadOnly"
	KeyNotifyFallback          = "notifications.fallbackDestinationIds"
	KeyNotifyCatchUp           = "notifications.catchUpHours"
	KeyNotifyMailboxAuthAlerts = "notifications.mailboxAuthAlerts"
	KeyMaxConcurrent           = "limits.maxConcurrentRequests"
	KeyMaxPerHost              = "limits.maxPerHost"
	KeyRequestTimeout          = "limits.requestTimeoutSeconds"
	KeyUploadBudgetMB          = "limits.uploadBudgetMB"
	KeyRetryBudget             = "limits.retryBudget"
	KeyHistoryRetention        = "limits.historyRetentionDays"
	KeySessionLifetime         = "security.sessionLifetimeHours"
	KeySensitiveReauth         = "security.requireReauthForSensitive"
)

// Instance-level setting keys live in the bootstrap profile, not in the
// preference table. They are still exposed through the web settings UI.
const (
	InstanceListenerHost     = "server.bindAddress"
	InstanceListenerPort     = "server.port"
	InstancePublicURL        = "server.publicBaseUrl"
	InstanceDataDir          = "server.dataDir"
	InstanceDBSQLitePath     = "database.sqlitePath"
	InstanceAllowlist        = "network.privateAllowlist"
	InstanceOAuthGmailID     = "connections.gmail.clientId"
	InstanceOAuthGmailSecret = "connections.gmail.clientSecret"
	InstanceOAuthGraphID     = "connections.graph.clientId"
	InstanceOAuthGraphSecret = "connections.graph.clientSecret"
)
