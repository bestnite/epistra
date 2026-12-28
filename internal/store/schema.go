package store

// SchemaVersion is the latest schema version known to this binary.
const SchemaVersion int64 = 18

type migration struct {
	Version    int64
	Statements []string
}

var baseSchema = []string{
	`CREATE TABLE IF NOT EXISTS meta (
		"key" TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS mailboxes (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		provider TEXT NOT NULL,
		email TEXT NOT NULL,
		provider_account_id TEXT NOT NULL DEFAULT '',
		display_name TEXT NOT NULL DEFAULT '',
		sort_order BIGINT NOT NULL DEFAULT 0,
		config_json TEXT NOT NULL DEFAULT '{}',
		state TEXT NOT NULL,
		status_message TEXT NOT NULL DEFAULT '',
		last_error TEXT NOT NULL DEFAULT '',
		created_at BIGINT NOT NULL,
		updated_at BIGINT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS mailbox_credentials (
		mailbox_id TEXT PRIMARY KEY REFERENCES mailboxes(id) ON DELETE CASCADE,
		kind TEXT NOT NULL,
		ciphertext TEXT NOT NULL,
		updated_at BIGINT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS folders (
		id TEXT PRIMARY KEY,
		mailbox_id TEXT NOT NULL,
		provider_id TEXT NOT NULL,
		name TEXT NOT NULL,
		parent_id TEXT NOT NULL DEFAULT '',
		role TEXT NOT NULL,
		unread_count BIGINT NOT NULL DEFAULT 0,
		total_count BIGINT NOT NULL DEFAULT 0,
		counts_known INTEGER NOT NULL DEFAULT 0,
		sort_order BIGINT NOT NULL DEFAULT 0,
		updated_at BIGINT NOT NULL,
		UNIQUE(mailbox_id, provider_id)
	)`,
	`CREATE TABLE IF NOT EXISTS messages (
		id TEXT PRIMARY KEY,
		mailbox_id TEXT NOT NULL,
		provider_id TEXT NOT NULL,
		thread_id TEXT NOT NULL DEFAULT '',
		subject TEXT NOT NULL DEFAULT '',
		from_name TEXT NOT NULL DEFAULT '',
		from_address TEXT NOT NULL DEFAULT '',
		reply_to TEXT NOT NULL DEFAULT '',
		to_json TEXT NOT NULL DEFAULT '[]',
		cc_json TEXT NOT NULL DEFAULT '[]',
		list_id TEXT NOT NULL DEFAULT '',
		snippet TEXT NOT NULL DEFAULT '',
		received_ms BIGINT NOT NULL,
		date_ms BIGINT NOT NULL DEFAULT 0,
		unread INTEGER NOT NULL DEFAULT 0,
		flagged INTEGER NOT NULL DEFAULT 0,
		junk INTEGER NOT NULL DEFAULT 0,
		phishing INTEGER NOT NULL DEFAULT 0,
		has_attachments INTEGER NOT NULL DEFAULT 0,
		size BIGINT NOT NULL DEFAULT 0,
		cached_at BIGINT NOT NULL DEFAULT 0,
		UNIQUE(mailbox_id, provider_id)
	)`,
	`CREATE TABLE IF NOT EXISTS message_folders (
		message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
		mailbox_id TEXT NOT NULL,
		folder_id TEXT NOT NULL,
		PRIMARY KEY(message_id, folder_id)
	)`,
	`CREATE TABLE IF NOT EXISTS sync_states (
		mailbox_id TEXT NOT NULL,
		scope TEXT NOT NULL,
		folder_id TEXT NOT NULL,
		cursor TEXT NOT NULL DEFAULT '',
		baseline_done INTEGER NOT NULL DEFAULT 0,
		last_success_at BIGINT NOT NULL DEFAULT 0,
		last_attempt_at BIGINT NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		failure_count BIGINT NOT NULL DEFAULT 0,
		next_run_at BIGINT NOT NULL DEFAULT 0,
		possible_gap INTEGER NOT NULL DEFAULT 0,
		gap_note TEXT NOT NULL DEFAULT '',
		updated_at BIGINT NOT NULL DEFAULT 0,
		PRIMARY KEY(mailbox_id, scope, folder_id)
	)`,
	`CREATE TABLE IF NOT EXISTS arrivals (
		id TEXT PRIMARY KEY,
		mailbox_id TEXT NOT NULL,
		message_id TEXT NOT NULL DEFAULT '',
		provider_id TEXT NOT NULL,
		kind TEXT NOT NULL,
		decision TEXT NOT NULL,
		rule_id TEXT NOT NULL DEFAULT '',
		destination_ids_json TEXT NOT NULL DEFAULT '[]',
		job_ids_json TEXT NOT NULL DEFAULT '[]',
		received_at BIGINT NOT NULL DEFAULT 0,
		recorded_at BIGINT NOT NULL DEFAULT 0,
		UNIQUE(mailbox_id, provider_id)
	)`,
	`CREATE TABLE IF NOT EXISTS settings (
		scope TEXT NOT NULL,
		owner_id TEXT NOT NULL,
		"key" TEXT NOT NULL,
		value TEXT NOT NULL,
		updated_at BIGINT NOT NULL,
		PRIMARY KEY(scope, owner_id, "key")
	)`,
	`CREATE TABLE IF NOT EXISTS drafts (
		id TEXT PRIMARY KEY,
		mailbox_id TEXT NOT NULL,
		version BIGINT NOT NULL DEFAULT 0,
		mode TEXT NOT NULL,
		subject TEXT NOT NULL DEFAULT '',
		to_json TEXT NOT NULL DEFAULT '[]',
		cc_json TEXT NOT NULL DEFAULT '[]',
		bcc_json TEXT NOT NULL DEFAULT '[]',
		reply_to TEXT NOT NULL DEFAULT '',
		in_reply_to TEXT NOT NULL DEFAULT '',
		"references" TEXT NOT NULL DEFAULT '',
		body_html TEXT NOT NULL DEFAULT '',
		body_text TEXT NOT NULL DEFAULT '',
		quote_html TEXT NOT NULL DEFAULT '',
		quote_text TEXT NOT NULL DEFAULT '',
		inline_upload_ids_json TEXT NOT NULL DEFAULT '[]',
		attachment_ids_json TEXT NOT NULL DEFAULT '[]',
		status TEXT NOT NULL,
		signature_auto INTEGER NOT NULL DEFAULT 0,
		unsubscribe_draft INTEGER NOT NULL DEFAULT 0,
		created_at BIGINT NOT NULL,
		updated_at BIGINT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS uploads (
		id TEXT PRIMARY KEY,
		mailbox_id TEXT NOT NULL,
		draft_id TEXT NOT NULL DEFAULT '',
		filename TEXT NOT NULL,
		content_type TEXT NOT NULL,
		size BIGINT NOT NULL DEFAULT 0,
		inline INTEGER NOT NULL DEFAULT 0,
		sha256 TEXT NOT NULL DEFAULT '',
		storage_key TEXT NOT NULL DEFAULT '',
		created_at BIGINT NOT NULL,
		updated_at BIGINT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS send_attempts (
		id TEXT PRIMARY KEY,
		mailbox_id TEXT NOT NULL,
		draft_id TEXT NOT NULL,
		draft_version BIGINT NOT NULL,
		idempotency_key TEXT NOT NULL,
		retry_of TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL,
		frozen_json TEXT NOT NULL DEFAULT '',
		frozen_upload_ids_json TEXT NOT NULL DEFAULT '[]',
		provider_message_id TEXT NOT NULL DEFAULT '',
		failed_recipients_json TEXT NOT NULL DEFAULT 'null',
		warning TEXT NOT NULL DEFAULT '',
		error TEXT NOT NULL DEFAULT '',
		recipients_json TEXT NOT NULL DEFAULT '[]',
		created_at BIGINT NOT NULL,
		updated_at BIGINT NOT NULL,
		UNIQUE(draft_id, idempotency_key)
	)`,
	`CREATE TABLE IF NOT EXISTS destinations (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		kind TEXT NOT NULL,
		enabled INTEGER NOT NULL DEFAULT 0,
		privacy_max TEXT NOT NULL,
		endpoint TEXT NOT NULL DEFAULT '',
		topic TEXT NOT NULL DEFAULT '',
		priority BIGINT NOT NULL DEFAULT 0,
		title_format TEXT NOT NULL DEFAULT '',
		click_link INTEGER NOT NULL DEFAULT 0,
		secret_ciphertext TEXT NOT NULL DEFAULT '',
		fingerprint TEXT NOT NULL DEFAULT '',
		created_at BIGINT NOT NULL,
		updated_at BIGINT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS rules (
		id TEXT PRIMARY KEY,
		position BIGINT NOT NULL DEFAULT 0,
		enabled INTEGER NOT NULL DEFAULT 0,
		mailbox_id TEXT NOT NULL DEFAULT '',
		match_from_addresses_json TEXT NOT NULL DEFAULT '[]',
		match_from_domains_json TEXT NOT NULL DEFAULT '[]',
		match_list_ids_json TEXT NOT NULL DEFAULT '[]',
		match_subject_json TEXT NOT NULL DEFAULT '[]',
		action TEXT NOT NULL,
		destination_ids_json TEXT NOT NULL DEFAULT '[]',
		created_at BIGINT NOT NULL,
		updated_at BIGINT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS notification_jobs (
		id TEXT PRIMARY KEY,
		event_id TEXT NOT NULL,
		destination_id TEXT NOT NULL,
		mailbox_id TEXT NOT NULL,
		message_id TEXT NOT NULL,
		status TEXT NOT NULL,
		attempts BIGINT NOT NULL DEFAULT 0,
		max_attempts BIGINT NOT NULL DEFAULT 0,
		next_attempt_at BIGINT NOT NULL DEFAULT 0,
		allowed_fields_json TEXT NOT NULL DEFAULT '[]',
		privacy_level TEXT NOT NULL DEFAULT '',
		payload_json TEXT NOT NULL DEFAULT '',
		endpoint_hash TEXT NOT NULL DEFAULT '',
		last_error TEXT NOT NULL DEFAULT '',
		last_http_status BIGINT NOT NULL DEFAULT 0,
		created_at BIGINT NOT NULL,
		updated_at BIGINT NOT NULL,
		finished_at BIGINT NOT NULL DEFAULT 0,
		UNIQUE(event_id, destination_id)
	)`,
	`CREATE TABLE IF NOT EXISTS notify_links (
		token_hash TEXT PRIMARY KEY,
		mailbox_id TEXT NOT NULL,
		message_id TEXT NOT NULL,
		provider_id TEXT NOT NULL,
		created_at BIGINT NOT NULL,
		expires_at BIGINT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS sessions (
		id TEXT PRIMARY KEY,
		token_hash TEXT NOT NULL UNIQUE,
		csrf TEXT NOT NULL,
		kind TEXT NOT NULL,
		user_agent TEXT NOT NULL DEFAULT '',
		created_at BIGINT NOT NULL,
		last_seen_at BIGINT NOT NULL DEFAULT 0,
		expires_at BIGINT NOT NULL,
		fresh_until BIGINT NOT NULL DEFAULT 0,
		revoked_at BIGINT NOT NULL DEFAULT 0
	)`,
	`CREATE TABLE IF NOT EXISTS oauth_states (
		state_hash TEXT PRIMARY KEY,
		session_id TEXT NOT NULL,
		provider TEXT NOT NULL,
		mailbox_id TEXT NOT NULL DEFAULT '',
		code_verifier_enc TEXT NOT NULL,
		redirect_uri TEXT NOT NULL,
		created_at BIGINT NOT NULL,
		expires_at BIGINT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS unsubscribe_attempts (
		id TEXT PRIMARY KEY,
		mailbox_id TEXT NOT NULL,
		message_id TEXT NOT NULL,
		method TEXT NOT NULL,
		target_host TEXT NOT NULL,
		status TEXT NOT NULL,
		http_status BIGINT NOT NULL DEFAULT 0,
		detail TEXT NOT NULL DEFAULT '',
		created_at BIGINT NOT NULL,
		updated_at BIGINT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS receipts (
		id TEXT PRIMARY KEY,
		mailbox_id TEXT NOT NULL,
		message_id TEXT NOT NULL,
		recipient TEXT NOT NULL,
		status TEXT NOT NULL,
		attempt_id TEXT NOT NULL DEFAULT '',
		detail TEXT NOT NULL DEFAULT '',
		created_at BIGINT NOT NULL,
		updated_at BIGINT NOT NULL,
		UNIQUE(mailbox_id, message_id, recipient)
	)`,
}

var indexSchema = []string{
	`CREATE INDEX IF NOT EXISTS idx_folders_mailbox_sort ON folders(mailbox_id, sort_order, provider_id)`,
	`CREATE INDEX IF NOT EXISTS idx_messages_mailbox_received ON messages(mailbox_id, received_ms DESC, id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_messages_received ON messages(received_ms DESC, id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_message_folders_mailbox_folder ON message_folders(mailbox_id, folder_id, message_id)`,
	`CREATE INDEX IF NOT EXISTS idx_folders_sync_mailbox ON folders(mailbox_id)`,
	`CREATE INDEX IF NOT EXISTS idx_drafts_mailbox_updated ON drafts(mailbox_id, updated_at DESC, id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_uploads_mailbox ON uploads(mailbox_id, created_at, id)`,
	`CREATE INDEX IF NOT EXISTS idx_uploads_draft ON uploads(draft_id, created_at, id)`,
	`CREATE INDEX IF NOT EXISTS idx_attempts_mailbox ON send_attempts(mailbox_id, created_at DESC, id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_attempts_draft_status ON send_attempts(draft_id, status, draft_version)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS uq_send_attempts_pending_revision ON send_attempts(draft_id, draft_version) WHERE status = 'pending' AND draft_id <> ''`,
	`CREATE INDEX IF NOT EXISTS idx_jobs_due ON notification_jobs(status, next_attempt_at, id)`,
	`CREATE INDEX IF NOT EXISTS idx_jobs_mailbox ON notification_jobs(mailbox_id, created_at DESC, id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_jobs_destination_status ON notification_jobs(destination_id, status)`,
	`CREATE INDEX IF NOT EXISTS idx_links_expires ON notify_links(expires_at)`,
	`CREATE INDEX IF NOT EXISTS idx_links_mailbox ON notify_links(mailbox_id)`,
	`CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions(expires_at)`,
	`CREATE INDEX IF NOT EXISTS idx_sessions_kind ON sessions(kind)`,
	`CREATE INDEX IF NOT EXISTS idx_oauth_states_expires ON oauth_states(expires_at)`,
	`CREATE INDEX IF NOT EXISTS idx_unsubscribe_latest ON unsubscribe_attempts(mailbox_id, message_id, method, target_host, created_at DESC, id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_unsubscribe_mailbox ON unsubscribe_attempts(mailbox_id, created_at DESC, id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_receipts_mailbox_message ON receipts(mailbox_id, message_id, created_at, id)`,
	`CREATE INDEX IF NOT EXISTS idx_settings_owner ON settings(owner_id)`,
	`CREATE INDEX IF NOT EXISTS idx_rules_position ON rules(position, id)`,
	`CREATE INDEX IF NOT EXISTS idx_arrivals_mailbox ON arrivals(mailbox_id, recorded_at DESC, id DESC)`,
}

var migrations = []migration{
	{
		Version:    1,
		Statements: append(append([]string{}, baseSchema...), indexSchema...),
	},
	{
		Version: 2,
		Statements: []string{
			`ALTER TABLE drafts ADD COLUMN from_name TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE drafts ADD COLUMN from_email TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE drafts ADD COLUMN priority TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE drafts ADD COLUMN request_receipt INTEGER NOT NULL DEFAULT 0`,
		},
	},
	{
		Version: 3,
		Statements: []string{
			`ALTER TABLE destinations ADD COLUMN client_id TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		Version: 4,
		Statements: []string{
			`CREATE TABLE IF NOT EXISTS content_jobs (
				id TEXT PRIMARY KEY,
				mailbox_id TEXT NOT NULL,
				message_id TEXT NOT NULL,
				provider_id TEXT NOT NULL,
				folder_id TEXT NOT NULL DEFAULT '',
				source TEXT NOT NULL,
				state TEXT NOT NULL,
				attempts BIGINT NOT NULL DEFAULT 0,
				bytes BIGINT NOT NULL DEFAULT 0,
				last_error TEXT NOT NULL DEFAULT '',
				next_attempt_at BIGINT NOT NULL DEFAULT 0,
				created_at BIGINT NOT NULL,
				updated_at BIGINT NOT NULL,
				finished_at BIGINT NOT NULL DEFAULT 0,
				UNIQUE(mailbox_id, message_id, source)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_content_jobs_due ON content_jobs(mailbox_id, state, next_attempt_at, id)`,
			`CREATE INDEX IF NOT EXISTS idx_content_jobs_source ON content_jobs(mailbox_id, source, state)`,
		},
	},
	{
		Version: 5,
		Statements: []string{
			`ALTER TABLE messages ADD COLUMN thread_key TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE messages ADD COLUMN rfc_message_id TEXT NOT NULL DEFAULT ''`,
			`CREATE TABLE IF NOT EXISTS message_refs (
				mailbox_id TEXT NOT NULL,
				ref_id TEXT NOT NULL,
				message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
				PRIMARY KEY(mailbox_id, ref_id, message_id)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_message_refs_ref ON message_refs(mailbox_id, ref_id)`,
			`CREATE INDEX IF NOT EXISTS idx_message_refs_message ON message_refs(message_id)`,
			`UPDATE messages SET thread_key = CASE WHEN thread_id <> '' THEN 'p:' || thread_id ELSE 'm:' || id END WHERE thread_key = ''`,
			`CREATE INDEX IF NOT EXISTS idx_messages_mailbox_thread ON messages(mailbox_id, thread_key, received_ms DESC, id DESC)`,
			`CREATE INDEX IF NOT EXISTS idx_messages_mailbox_rfc_id ON messages(mailbox_id, rfc_message_id)`,
		},
	},
	{
		Version: 6,
		Statements: []string{
			`CREATE TABLE IF NOT EXISTS mcp_tokens (
				id TEXT PRIMARY KEY,
				name TEXT NOT NULL,
				token_prefix TEXT NOT NULL,
				token_hash TEXT NOT NULL UNIQUE,
				scopes_json TEXT NOT NULL DEFAULT '[]',
				created_at BIGINT NOT NULL,
				last_used_at BIGINT NOT NULL DEFAULT 0
			)`,
			`CREATE INDEX IF NOT EXISTS idx_mcp_tokens_created ON mcp_tokens(created_at DESC, id DESC)`,
		},
	},
	{
		Version: 7,
		Statements: []string{
			`CREATE TABLE IF NOT EXISTS message_headers (
				message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
				raw BYTEA NOT NULL,
				size BIGINT NOT NULL DEFAULT 0,
				truncated INTEGER NOT NULL DEFAULT 0,
				fetched_at BIGINT NOT NULL DEFAULT 0
			)`,
		},
	},
	{
		Version: 8,
		Statements: []string{
			`ALTER TABLE rules ADD COLUMN targets_json TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE notification_jobs ADD COLUMN delivery_json TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		Version: 9,
		Statements: []string{
			`CREATE TABLE IF NOT EXISTS ai_summaries (
				mailbox_id TEXT NOT NULL,
				message_id TEXT NOT NULL,
				lang TEXT NOT NULL,
				source_hash TEXT NOT NULL,
				model TEXT NOT NULL,
				summary TEXT NOT NULL,
				created_at BIGINT NOT NULL,
				updated_at BIGINT NOT NULL,
				PRIMARY KEY (message_id, lang)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_ai_summaries_mailbox ON ai_summaries(mailbox_id)`,
			`CREATE TABLE IF NOT EXISTS ai_config (
				id INTEGER PRIMARY KEY CHECK (id = 1),
				base_url TEXT NOT NULL DEFAULT '',
				api_key_cipher TEXT NOT NULL DEFAULT '',
				model TEXT NOT NULL DEFAULT '',
				summary_language TEXT NOT NULL DEFAULT 'zh-CN',
				updated_at BIGINT NOT NULL DEFAULT 0
			)`,
		},
	},
	{
		Version: 10,
		Statements: []string{
			`ALTER TABLE ai_config ADD COLUMN summary_prompt TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		Version: 11,
		Statements: []string{
			`CREATE TABLE ai_summaries_v2 (
				mailbox_id TEXT NOT NULL,
				message_id TEXT NOT NULL,
				prompt_hash TEXT NOT NULL,
				source_hash TEXT NOT NULL,
				model TEXT NOT NULL,
				summary TEXT NOT NULL,
				created_at BIGINT NOT NULL,
				updated_at BIGINT NOT NULL,
				PRIMARY KEY (message_id, prompt_hash)
			)`,
			`DROP TABLE ai_summaries`,
			`ALTER TABLE ai_summaries_v2 RENAME TO ai_summaries`,
			`CREATE INDEX idx_ai_summaries_mailbox ON ai_summaries(mailbox_id)`,
			`CREATE TABLE ai_config_v2 (
				id INTEGER PRIMARY KEY CHECK (id = 1),
				base_url TEXT NOT NULL DEFAULT '',
				api_key_cipher TEXT NOT NULL DEFAULT '',
				model TEXT NOT NULL DEFAULT '',
				summary_prompt TEXT NOT NULL DEFAULT '',
				updated_at BIGINT NOT NULL DEFAULT 0
			)`,
			`INSERT INTO ai_config_v2 (id, base_url, api_key_cipher, model, summary_prompt, updated_at)
				SELECT id, base_url, api_key_cipher, model, summary_prompt, updated_at FROM ai_config`,
			`DROP TABLE ai_config`,
			`ALTER TABLE ai_config_v2 RENAME TO ai_config`,
		},
	},
	{
		Version: 12,
		Statements: []string{
			`CREATE TABLE ai_summaries_v3 (
				mailbox_id TEXT NOT NULL,
				message_id TEXT NOT NULL,
				model TEXT NOT NULL,
				summary TEXT NOT NULL,
				created_at BIGINT NOT NULL,
				updated_at BIGINT NOT NULL,
				PRIMARY KEY (message_id)
			)`,
			`INSERT INTO ai_summaries_v3 (mailbox_id, message_id, model, summary, created_at, updated_at)
				SELECT mailbox_id, message_id, model, summary, created_at, updated_at
				FROM (
					SELECT mailbox_id, message_id, model, summary, created_at, updated_at,
						ROW_NUMBER() OVER (PARTITION BY message_id ORDER BY updated_at DESC, prompt_hash DESC) AS rn
					FROM ai_summaries
				) ranked
				WHERE rn = 1`,
			`DROP TABLE ai_summaries`,
			`ALTER TABLE ai_summaries_v3 RENAME TO ai_summaries`,
			`CREATE INDEX idx_ai_summaries_mailbox ON ai_summaries(mailbox_id)`,
			`ALTER TABLE ai_config ADD COLUMN provider TEXT NOT NULL DEFAULT 'openai'`,
			`ALTER TABLE ai_config ADD COLUMN thinking TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		Version: 13,
		Statements: []string{
			`ALTER TABLE ai_config ADD COLUMN compose_prompt TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE ai_config ADD COLUMN polish_prompt TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		Version: 14,
		Statements: []string{
			// Covering index for threadCandidateKeys' mailbox_id + thread_id lookup.
			`CREATE INDEX IF NOT EXISTS idx_messages_mailbox_thread_id ON messages(mailbox_id, thread_id, thread_key)`,
		},
	},
	{
		// Version 15 reserves the schema version for the optional SQLite FTS5
		// message search index. The index is created lazily by the SQLite store
		// so it can be omitted when FTS5/trigram is unavailable and so an empty
		// fresh database stays limited to the base schema tables. Existing rows
		// are backfilled by rebuilding the index when it is first created.
		Version:    15,
		Statements: []string{},
	},
	{
		Version: 16,
		Statements: []string{
			`ALTER TABLE destinations ADD COLUMN chat_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE destinations ADD COLUMN message_thread_id BIGINT NOT NULL DEFAULT 0`,
			`ALTER TABLE destinations ADD COLUMN format TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE destinations ADD COLUMN silent INTEGER NOT NULL DEFAULT 0`,
		},
	},
	{
		Version: 17,
		Statements: []string{
			`CREATE TABLE IF NOT EXISTS mutation_jobs (
				seq INTEGER PRIMARY KEY AUTOINCREMENT,
				id TEXT NOT NULL UNIQUE,
				request_id TEXT NOT NULL DEFAULT '',
				request_hash TEXT NOT NULL DEFAULT '',
				mailbox_id TEXT NOT NULL,
				message_id TEXT NOT NULL,
				provider_id TEXT NOT NULL,
				op TEXT NOT NULL,
				folder_id TEXT NOT NULL DEFAULT '',
				folder_label_id TEXT NOT NULL DEFAULT '',
				state TEXT NOT NULL,
				attempts BIGINT NOT NULL DEFAULT 0,
				last_error TEXT NOT NULL DEFAULT '',
				unsupported INTEGER NOT NULL DEFAULT 0,
				next_attempt_at BIGINT NOT NULL DEFAULT 0,
				created_at BIGINT NOT NULL,
				updated_at BIGINT NOT NULL,
				finished_at BIGINT NOT NULL DEFAULT 0
			)`,
			`CREATE INDEX IF NOT EXISTS idx_mutation_jobs_due ON mutation_jobs(state, next_attempt_at, seq)`,
			`CREATE INDEX IF NOT EXISTS idx_mutation_jobs_message ON mutation_jobs(mailbox_id, provider_id, seq)`,
			`CREATE INDEX IF NOT EXISTS idx_mutation_jobs_request ON mutation_jobs(request_id) WHERE request_id <> ''`,
		},
	},
	{
		Version: 18,
		Statements: []string{
			`CREATE TABLE IF NOT EXISTS telegram_actions (
				token_hash TEXT PRIMARY KEY,
				destination_id TEXT NOT NULL,
				chat_id TEXT NOT NULL,
				mailbox_id TEXT NOT NULL,
				message_id TEXT NOT NULL,
				created_at BIGINT NOT NULL,
				expires_at BIGINT NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_telegram_actions_expires ON telegram_actions(expires_at)`,
			`CREATE INDEX IF NOT EXISTS idx_telegram_actions_mailbox ON telegram_actions(mailbox_id)`,
			`CREATE INDEX IF NOT EXISTS idx_telegram_actions_destination ON telegram_actions(destination_id)`,
			`CREATE TABLE IF NOT EXISTS telegram_pollers (
				token_hash TEXT PRIMARY KEY,
				next_update_id BIGINT NOT NULL DEFAULT 0,
				chats_json TEXT NOT NULL DEFAULT '[]',
				last_error TEXT NOT NULL DEFAULT '',
				updated_at BIGINT NOT NULL DEFAULT 0
			)`,
		},
	},
}
