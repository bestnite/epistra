package store

import (
	"context"
	"fmt"
	"time"

	"mail/internal/domain"
)

type destinationRepo struct{ s *Store }

const destinationCols = `id, name, kind, enabled, privacy_max, endpoint, topic,
	client_id, priority, title_format, click_link, chat_id, message_thread_id,
	format, silent, secret_ciphertext, fingerprint, created_at, updated_at`

func scanDestination(row rowScanner) (*domain.Destination, error) {
	var d domain.Destination
	var enabled, clickLink, silent, priority, threadID, createdAt, updatedAt int64
	err := row.Scan(&d.ID, &d.Name, &d.Kind, &enabled, &d.PrivacyMax, &d.Endpoint,
		&d.Topic, &d.ClientID, &priority, &d.TitleFormat, &clickLink, &d.ChatID,
		&threadID, &d.Format, &silent, &d.SecretCiphertext,
		&d.Fingerprint, &createdAt, &updatedAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	d.Enabled = intBool(enabled)
	d.ClickLink = intBool(clickLink)
	d.Silent = intBool(silent)
	d.Priority = int(priority)
	d.MessageThreadID = threadID
	d.CreatedAt = fromMS(createdAt)
	d.UpdatedAt = fromMS(updatedAt)
	if d.SecretCiphertext != "" {
		d.HasSecret = true
		d.HasToken = true
	}
	return &d, nil
}

func (r *destinationRepo) CreateDestination(ctx context.Context, d *domain.Destination) error {
	if d == nil {
		return errInvalid("nil destination")
	}
	_, err := r.s.exec(ctx, `INSERT INTO destinations (
		id, name, kind, enabled, privacy_max, endpoint, topic, client_id, priority,
		title_format, click_link, chat_id, message_thread_id, format, silent,
		secret_ciphertext, fingerprint, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.ID, d.Name, d.Kind, boolInt(d.Enabled), d.PrivacyMax, d.Endpoint,
		d.Topic, d.ClientID, d.Priority, d.TitleFormat, boolInt(d.ClickLink),
		d.ChatID, d.MessageThreadID, d.Format, boolInt(d.Silent),
		d.SecretCiphertext, d.Fingerprint, ms(d.CreatedAt), ms(d.UpdatedAt))
	return mapWriteError("create destination", err)
}

func (r *destinationRepo) UpdateDestination(ctx context.Context, d *domain.Destination) error {
	if d == nil {
		return errInvalid("nil destination")
	}
	res, err := r.s.exec(ctx, `UPDATE destinations SET
		name = ?, kind = ?, enabled = ?, privacy_max = ?, endpoint = ?, topic = ?,
		client_id = ?, priority = ?, title_format = ?, click_link = ?, chat_id = ?,
		message_thread_id = ?, format = ?, silent = ?,
		secret_ciphertext = ?, fingerprint = ?, updated_at = ?
		WHERE id = ?`,
		d.Name, d.Kind, boolInt(d.Enabled), d.PrivacyMax, d.Endpoint, d.Topic,
		d.ClientID, d.Priority, d.TitleFormat, boolInt(d.ClickLink), d.ChatID,
		d.MessageThreadID, d.Format, boolInt(d.Silent), d.SecretCiphertext,
		d.Fingerprint, ms(d.UpdatedAt), d.ID)
	if err != nil {
		return mapWriteError("update destination", err)
	}
	return requireAffected(res, "update destination")
}

func (r *destinationRepo) UpdateDestinationIfUnchanged(ctx context.Context, d *domain.Destination, expected *domain.Destination) error {
	if d == nil || expected == nil {
		return errInvalid("nil destination")
	}
	res, err := r.s.exec(ctx, `UPDATE destinations SET
		name = ?, kind = ?, enabled = ?, privacy_max = ?, endpoint = ?, topic = ?,
		client_id = ?, priority = ?, title_format = ?, click_link = ?, chat_id = ?,
		message_thread_id = ?, format = ?, silent = ?,
		secret_ciphertext = ?, fingerprint = ?, updated_at = ?
		WHERE id = ? AND updated_at = ? AND name = ? AND kind = ? AND enabled = ?
		AND privacy_max = ? AND endpoint = ? AND topic = ? AND client_id = ?
		AND priority = ? AND title_format = ? AND click_link = ? AND chat_id = ?
		AND message_thread_id = ? AND format = ? AND silent = ?
		AND secret_ciphertext = ? AND fingerprint = ?`,
		d.Name, d.Kind, boolInt(d.Enabled), d.PrivacyMax, d.Endpoint, d.Topic,
		d.ClientID, d.Priority, d.TitleFormat, boolInt(d.ClickLink), d.ChatID,
		d.MessageThreadID, d.Format, boolInt(d.Silent), d.SecretCiphertext,
		d.Fingerprint, ms(d.UpdatedAt), d.ID,
		ms(expected.UpdatedAt), expected.Name, expected.Kind, boolInt(expected.Enabled),
		expected.PrivacyMax, expected.Endpoint, expected.Topic, expected.ClientID,
		expected.Priority, expected.TitleFormat, boolInt(expected.ClickLink), expected.ChatID,
		expected.MessageThreadID, expected.Format, boolInt(expected.Silent),
		expected.SecretCiphertext, expected.Fingerprint)
	if err != nil {
		return mapWriteError("update destination", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		if _, gerr := r.GetDestination(ctx, d.ID); gerr != nil {
			return gerr
		}
		return fmt.Errorf("%w: destination changed concurrently", domain.ErrConflict)
	}
	return nil
}

func (r *destinationRepo) GetDestination(ctx context.Context, id string) (*domain.Destination, error) {
	return scanDestination(r.s.queryRow(ctx, `SELECT `+destinationCols+`
		FROM destinations WHERE id = ?`, id))
}

func (r *destinationRepo) ListDestinations(ctx context.Context) ([]domain.Destination, error) {
	rows, err := r.s.query(ctx, `SELECT `+destinationCols+` FROM destinations
		ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.Destination, 0)
	for rows.Next() {
		d, err := scanDestination(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *destinationRepo) DeleteDestination(ctx context.Context, id string) error {
	_, err := r.s.exec(ctx, `DELETE FROM destinations WHERE id = ?`, id)
	return err
}

type ruleRepo struct{ s *Store }

const ruleCols = `id, position, enabled, mailbox_id, match_from_addresses_json,
	match_from_domains_json, match_list_ids_json, match_subject_json, action,
	destination_ids_json, targets_json, created_at, updated_at`

func scanRule(row rowScanner) (*domain.Rule, error) {
	var rule domain.Rule
	var enabled, position, createdAt, updatedAt int64
	var fromAddrs, fromDomains, listIDs, subjects, destIDs, targetsJSON string
	err := row.Scan(&rule.ID, &position, &enabled, &rule.MailboxID, &fromAddrs,
		&fromDomains, &listIDs, &subjects, &rule.Action, &destIDs, &targetsJSON, &createdAt, &updatedAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	rule.Position = int(position)
	rule.Enabled = intBool(enabled)
	rule.CreatedAt = fromMS(createdAt)
	rule.UpdatedAt = fromMS(updatedAt)
	if rule.MatchFromAddresses, err = parseSlice[string](fromAddrs); err != nil {
		return nil, err
	}
	if rule.MatchFromDomains, err = parseSlice[string](fromDomains); err != nil {
		return nil, err
	}
	if rule.MatchListIDs, err = parseSlice[string](listIDs); err != nil {
		return nil, err
	}
	if rule.MatchSubject, err = parseSlice[string](subjects); err != nil {
		return nil, err
	}
	if targetsJSON != "" {
		if rule.Targets, err = parseSlice[domain.RuleTarget](targetsJSON); err != nil {
			return nil, err
		}
	} else {
		// Rules written before targets_json existed stored only destination ids.
		// They become targets with no overrides.
		ids, err := parseSlice[string](destIDs)
		if err != nil {
			return nil, err
		}
		rule.Targets = domain.RuleTargetsFromIDs(ids)
	}
	return &rule, nil
}

func ruleJSON(r *domain.Rule) (a, b, c, d, targets, ids string, err error) {
	if a, err = jsonSlice(r.MatchFromAddresses); err != nil {
		return
	}
	if b, err = jsonSlice(r.MatchFromDomains); err != nil {
		return
	}
	if c, err = jsonSlice(r.MatchListIDs); err != nil {
		return
	}
	if d, err = jsonSlice(r.MatchSubject); err != nil {
		return
	}
	if targets, err = jsonSlice(r.Targets); err != nil {
		return
	}
	ids, err = jsonSlice(domain.RuleTargetIDs(r.Targets))
	return
}

func (r *ruleRepo) CreateRule(ctx context.Context, rule *domain.Rule) error {
	if rule == nil {
		return errInvalid("nil rule")
	}
	fromAddrs, fromDomains, listIDs, subjects, targets, destIDs, err := ruleJSON(rule)
	if err != nil {
		return err
	}
	_, err = r.s.exec(ctx, `INSERT INTO rules (
		id, position, enabled, mailbox_id, match_from_addresses_json,
		match_from_domains_json, match_list_ids_json, match_subject_json, action,
		destination_ids_json, targets_json, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rule.ID, rule.Position, boolInt(rule.Enabled), rule.MailboxID,
		fromAddrs, fromDomains, listIDs, subjects, rule.Action, destIDs, targets,
		ms(rule.CreatedAt), ms(rule.UpdatedAt))
	return mapWriteError("create rule", err)
}

func (r *ruleRepo) UpdateRule(ctx context.Context, rule *domain.Rule) error {
	if rule == nil {
		return errInvalid("nil rule")
	}
	fromAddrs, fromDomains, listIDs, subjects, targets, destIDs, err := ruleJSON(rule)
	if err != nil {
		return err
	}
	res, err := r.s.exec(ctx, `UPDATE rules SET
		position = ?, enabled = ?, mailbox_id = ?, match_from_addresses_json = ?,
		match_from_domains_json = ?, match_list_ids_json = ?, match_subject_json = ?,
		action = ?, destination_ids_json = ?, targets_json = ?, updated_at = ?
		WHERE id = ?`,
		rule.Position, boolInt(rule.Enabled), rule.MailboxID, fromAddrs,
		fromDomains, listIDs, subjects, rule.Action, destIDs, targets,
		ms(rule.UpdatedAt), rule.ID)
	if err != nil {
		return mapWriteError("update rule", err)
	}
	return requireAffected(res, "update rule")
}

func (r *ruleRepo) GetRule(ctx context.Context, id string) (*domain.Rule, error) {
	return scanRule(r.s.queryRow(ctx, `SELECT `+ruleCols+` FROM rules WHERE id = ?`, id))
}

func (r *ruleRepo) ListRules(ctx context.Context) ([]domain.Rule, error) {
	rows, err := r.s.query(ctx, `SELECT `+ruleCols+` FROM rules ORDER BY position ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.Rule, 0)
	for rows.Next() {
		rule, err := scanRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rule)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *ruleRepo) DeleteRule(ctx context.Context, id string) error {
	_, err := r.s.exec(ctx, `DELETE FROM rules WHERE id = ?`, id)
	return err
}

func (r *ruleRepo) ReorderRules(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return r.s.withTx(ctx, func(ts *Store) error {
		now := ms(time.Now())
		for i, id := range ids {
			res, err := ts.exec(ctx, `UPDATE rules SET position = ?, updated_at = ? WHERE id = ?`,
				i, now, id)
			if err != nil {
				return err
			}
			if err := requireAffected(res, "reorder rules"); err != nil {
				return err
			}
		}
		return nil
	})
}
