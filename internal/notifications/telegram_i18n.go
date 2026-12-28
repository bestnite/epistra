package notifications

import (
	"strings"
)

const telegramDefaultLocale = "zh-CN"

// telegramLocaleCatalogs holds the server-side copy used in Telegram
// notifications, inline action buttons and callback toasts. Locales mirror the
// interface languages supported by the web application's appearance.language
// setting.
var telegramLocaleCatalogs = map[string]map[string]string{
	"zh-CN": {
		"openMessage":          "打开邮件",
		"markRead":             "标记已读",
		"star":                 "加星标",
		"archive":              "归档",
		"junk":                 "垃圾邮件",
		"delete":               "删除",
		"newMail":              "新邮件",
		"testTitle":            "测试通知",
		"testBody":             "这是一条测试通知。",
		"fromLabel":            "发件人",
		"toLabel":              "收件人",
		"subjectLabel":         "主题",
		"authTitleWithMailbox": "需要重新授权：{mailbox}",
		"authTitle":            "邮箱需要重新授权",
		"authBodyWithMailbox":  "邮箱：{mailbox}\n授权已过期，请在设置中重新授权。",
		"authBody":             "授权已过期，请在设置中重新授权。",
		"queued":               "已加入队列：{action}",
		"expired":              "此操作链接已过期。",
		"denied":               "此操作不可用。",
		"reauthRequired":       "邮箱需要重新授权。",
		"mailboxNotFound":      "未找到邮箱。",
		"unsupported":          "该邮箱不支持此操作。",
		"invalidAction":        "无效操作。",
		"queueFailed":          "无法将操作加入队列。",
	},
	"zh-TW": {
		"openMessage":          "開啟郵件",
		"markRead":             "標記已讀",
		"star":                 "加星號",
		"archive":              "封存",
		"junk":                 "垃圾郵件",
		"delete":               "刪除",
		"newMail":              "新郵件",
		"testTitle":            "測試通知",
		"testBody":             "這是一則測試通知。",
		"fromLabel":            "寄件者",
		"toLabel":              "收件者",
		"subjectLabel":         "主旨",
		"authTitleWithMailbox": "需要重新授權：{mailbox}",
		"authTitle":            "郵箱需要重新授權",
		"authBodyWithMailbox":  "郵箱：{mailbox}\n授權已過期，請在設定中重新授權。",
		"authBody":             "授權已過期，請在設定中重新授權。",
		"queued":               "已加入佇列：{action}",
		"expired":              "此操作連結已過期。",
		"denied":               "此操作無法使用。",
		"reauthRequired":       "郵箱需要重新授權。",
		"mailboxNotFound":      "找不到郵箱。",
		"unsupported":          "此郵箱不支援此操作。",
		"invalidAction":        "無效操作。",
		"queueFailed":          "無法將操作加入佇列。",
	},
	"en": {
		"openMessage":          "Open message",
		"markRead":             "Mark read",
		"star":                 "Star",
		"archive":              "Archive",
		"junk":                 "Junk",
		"delete":               "Delete",
		"newMail":              "New mail",
		"testTitle":            "Test notification",
		"testBody":             "This is a test notification.",
		"fromLabel":            "From",
		"toLabel":              "To",
		"subjectLabel":         "Subject",
		"authTitleWithMailbox": "Reauthorization required: {mailbox}",
		"authTitle":            "Mailbox reauthorization required",
		"authBodyWithMailbox":  "Mailbox: {mailbox}\nAuthorization expired. Reauthorize in Settings.",
		"authBody":             "Authorization expired. Reauthorize in Settings.",
		"queued":               "Queued: {action}",
		"expired":              "This action link has expired.",
		"denied":               "This action is not available.",
		"reauthRequired":       "The mailbox needs reauthorization.",
		"mailboxNotFound":      "The mailbox was not found.",
		"unsupported":          "This action is not supported by the mailbox.",
		"invalidAction":        "Invalid action.",
		"queueFailed":          "Could not queue the action.",
	},
	"ja": {
		"openMessage":          "メッセージを開く",
		"markRead":             "既読にする",
		"star":                 "スターを付ける",
		"archive":              "アーカイブ",
		"junk":                 "迷惑メール",
		"delete":               "削除",
		"newMail":              "新着メール",
		"testTitle":            "テスト通知",
		"testBody":             "これはテスト通知です。",
		"fromLabel":            "差出人",
		"toLabel":              "宛先",
		"subjectLabel":         "件名",
		"authTitleWithMailbox": "再認証が必要です: {mailbox}",
		"authTitle":            "メールボックスの再認証が必要です",
		"authBodyWithMailbox":  "メールボックス: {mailbox}\n認証の有効期限が切れました。設定で再認証してください。",
		"authBody":             "認証の有効期限が切れました。設定で再認証してください。",
		"queued":               "キューに追加: {action}",
		"expired":              "この操作リンクの有効期限は切れています。",
		"denied":               "この操作は利用できません。",
		"reauthRequired":       "メールボックスの再認証が必要です。",
		"mailboxNotFound":      "メールボックスが見つかりません。",
		"unsupported":          "このメールボックスではこの操作はサポートされていません。",
		"invalidAction":        "無効な操作です。",
		"queueFailed":          "操作をキューに追加できませんでした。",
	},
	"ko": {
		"openMessage":          "메일 열기",
		"markRead":             "읽음으로 표시",
		"star":                 "별표 추가",
		"archive":              "보관",
		"junk":                 "스팸",
		"delete":               "삭제",
		"newMail":              "새 메일",
		"testTitle":            "테스트 알림",
		"testBody":             "테스트 알림입니다.",
		"fromLabel":            "보낸 사람",
		"toLabel":              "받는 사람",
		"subjectLabel":         "제목",
		"authTitleWithMailbox": "재인증 필요: {mailbox}",
		"authTitle":            "메일함 재인증이 필요합니다",
		"authBodyWithMailbox":  "메일함: {mailbox}\n인증이 만료되었습니다. 설정에서 다시 인증하세요.",
		"authBody":             "인증이 만료되었습니다. 설정에서 다시 인증하세요.",
		"queued":               "대기열에 추가됨: {action}",
		"expired":              "이 작업 링크가 만료되었습니다.",
		"denied":               "이 작업은 사용할 수 없습니다.",
		"reauthRequired":       "메일함 재인증이 필요합니다.",
		"mailboxNotFound":      "메일함을 찾을 수 없습니다.",
		"unsupported":          "이 메일함에서는 이 작업을 지원하지 않습니다.",
		"invalidAction":        "잘못된 작업입니다.",
		"queueFailed":          "작업을 대기열에 추가하지 못했습니다.",
	},
	"es": {
		"openMessage":          "Abrir mensaje",
		"markRead":             "Marcar como leído",
		"star":                 "Destacar",
		"archive":              "Archivar",
		"junk":                 "Correo no deseado",
		"delete":               "Eliminar",
		"newMail":              "Correo nuevo",
		"testTitle":            "Notificación de prueba",
		"testBody":             "Esta es una notificación de prueba.",
		"fromLabel":            "De",
		"toLabel":              "Para",
		"subjectLabel":         "Asunto",
		"authTitleWithMailbox": "Es necesario volver a autorizar: {mailbox}",
		"authTitle":            "Se requiere reautorización del buzón",
		"authBodyWithMailbox":  "Buzón: {mailbox}\nLa autorización ha caducado. Vuelve a autorizar en Ajustes.",
		"authBody":             "La autorización ha caducado. Vuelve a autorizar en Ajustes.",
		"queued":               "En cola: {action}",
		"expired":              "Este enlace de acción ha caducado.",
		"denied":               "Esta acción no está disponible.",
		"reauthRequired":       "El buzón necesita reautorización.",
		"mailboxNotFound":      "No se encontró el buzón.",
		"unsupported":          "El buzón no admite esta acción.",
		"invalidAction":        "Acción no válida.",
		"queueFailed":          "No se pudo poner la acción en cola.",
	},
	"fr": {
		"openMessage":          "Ouvrir le message",
		"markRead":             "Marquer comme lu",
		"star":                 "Ajouter une étoile",
		"archive":              "Archiver",
		"junk":                 "Indésirable",
		"delete":               "Supprimer",
		"newMail":              "Nouveau courrier",
		"testTitle":            "Notification de test",
		"testBody":             "Ceci est une notification de test.",
		"fromLabel":            "De",
		"toLabel":              "À",
		"subjectLabel":         "Objet",
		"authTitleWithMailbox": "Réautorisation requise : {mailbox}",
		"authTitle":            "Réautorisation de la boîte aux lettres requise",
		"authBodyWithMailbox":  "Boîte aux lettres : {mailbox}\nL’autorisation a expiré. Réautorisez dans les paramètres.",
		"authBody":             "L’autorisation a expiré. Réautorisez dans les paramètres.",
		"queued":               "En file d’attente : {action}",
		"expired":              "Ce lien d’action a expiré.",
		"denied":               "Cette action n’est pas disponible.",
		"reauthRequired":       "La boîte aux lettres doit être réautorisée.",
		"mailboxNotFound":      "Boîte aux lettres introuvable.",
		"unsupported":          "Cette action n’est pas prise en charge par la boîte aux lettres.",
		"invalidAction":        "Action non valide.",
		"queueFailed":          "Impossible de mettre l’action en file d’attente.",
	},
	"de": {
		"openMessage":          "Nachricht öffnen",
		"markRead":             "Als gelesen markieren",
		"star":                 "Mit Stern markieren",
		"archive":              "Archivieren",
		"junk":                 "Spam",
		"delete":               "Löschen",
		"newMail":              "Neue E-Mail",
		"testTitle":            "Testbenachrichtigung",
		"testBody":             "Dies ist eine Testbenachrichtigung.",
		"fromLabel":            "Von",
		"toLabel":              "An",
		"subjectLabel":         "Betreff",
		"authTitleWithMailbox": "Erneute Autorisierung erforderlich: {mailbox}",
		"authTitle":            "Erneute Autorisierung des Postfachs erforderlich",
		"authBodyWithMailbox":  "Postfach: {mailbox}\nDie Autorisierung ist abgelaufen. Bitte in den Einstellungen erneut autorisieren.",
		"authBody":             "Die Autorisierung ist abgelaufen. Bitte in den Einstellungen erneut autorisieren.",
		"queued":               "In Warteschlange: {action}",
		"expired":              "Dieser Aktionslink ist abgelaufen.",
		"denied":               "Diese Aktion ist nicht verfügbar.",
		"reauthRequired":       "Das Postfach muss erneut autorisiert werden.",
		"mailboxNotFound":      "Das Postfach wurde nicht gefunden.",
		"unsupported":          "Diese Aktion wird vom Postfach nicht unterstützt.",
		"invalidAction":        "Ungültige Aktion.",
		"queueFailed":          "Die Aktion konnte nicht in die Warteschlange gestellt werden.",
	},
	"pt-BR": {
		"openMessage":          "Abrir mensagem",
		"markRead":             "Marcar como lido",
		"star":                 "Marcar com estrela",
		"archive":              "Arquivar",
		"junk":                 "Lixo eletrônico",
		"delete":               "Excluir",
		"newMail":              "Novo e-mail",
		"testTitle":            "Notificação de teste",
		"testBody":             "Esta é uma notificação de teste.",
		"fromLabel":            "De",
		"toLabel":              "Para",
		"subjectLabel":         "Assunto",
		"authTitleWithMailbox": "Reautorização necessária: {mailbox}",
		"authTitle":            "Reautorização da caixa de correio necessária",
		"authBodyWithMailbox":  "Caixa de correio: {mailbox}\nA autorização expirou. Reautorize nas Configurações.",
		"authBody":             "A autorização expirou. Reautorize nas Configurações.",
		"queued":               "Na fila: {action}",
		"expired":              "Este link de ação expirou.",
		"denied":               "Esta ação não está disponível.",
		"reauthRequired":       "A caixa de correio precisa de reautorização.",
		"mailboxNotFound":      "Caixa de correio não encontrada.",
		"unsupported":          "A caixa de correio não oferece suporte a esta ação.",
		"invalidAction":        "Ação inválida.",
		"queueFailed":          "Não foi possível colocar a ação na fila.",
	},
	"ru": {
		"openMessage":          "Открыть письмо",
		"markRead":             "Отметить прочитанным",
		"star":                 "Добавить звезду",
		"archive":              "В архив",
		"junk":                 "Спам",
		"delete":               "Удалить",
		"newMail":              "Новое письмо",
		"testTitle":            "Тестовое уведомление",
		"testBody":             "Это тестовое уведомление.",
		"fromLabel":            "От",
		"toLabel":              "Кому",
		"subjectLabel":         "Тема",
		"authTitleWithMailbox": "Требуется повторная авторизация: {mailbox}",
		"authTitle":            "Требуется повторная авторизация почтового ящика",
		"authBodyWithMailbox":  "Почтовый ящик: {mailbox}\nСрок авторизации истёк. Повторно авторизуйтесь в настройках.",
		"authBody":             "Срок авторизации истёк. Повторно авторизуйтесь в настройках.",
		"queued":               "В очереди: {action}",
		"expired":              "Срок действия этой ссылки действия истёк.",
		"denied":               "Это действие недоступно.",
		"reauthRequired":       "Почтовому ящику требуется повторная авторизация.",
		"mailboxNotFound":      "Почтовый ящик не найден.",
		"unsupported":          "Почтовый ящик не поддерживает это действие.",
		"invalidAction":        "Недопустимое действие.",
		"queueFailed":          "Не удалось добавить действие в очередь.",
	},
}

func normalizeTelegramLocale(raw string) string {
	value := strings.TrimSpace(raw)
	if _, ok := telegramLocaleCatalogs[value]; ok {
		return value
	}
	return telegramDefaultLocale
}

func telegramPhrase(locale, key string) string {
	locale = normalizeTelegramLocale(locale)
	if pack := telegramLocaleCatalogs[locale]; pack != nil {
		if text, ok := pack[key]; ok && text != "" {
			return text
		}
	}
	if pack := telegramLocaleCatalogs[telegramDefaultLocale]; pack != nil {
		if text, ok := pack[key]; ok {
			return text
		}
	}
	return key
}

func telegramFormatMessage(locale, key string, params map[string]string) string {
	text := telegramPhrase(locale, key)
	for name, value := range params {
		text = strings.ReplaceAll(text, "{"+name+"}", value)
	}
	return text
}

var telegramActionLabelKeys = map[string]string{
	"read":    "markRead",
	"star":    "star",
	"archive": "archive",
	"junk":    "junk",
	"delete":  "delete",
}

func telegramActionLabel(locale, action string) string {
	if key, ok := telegramActionLabelKeys[action]; ok {
		return telegramPhrase(locale, key)
	}
	return action
}

func renderTitleLocalized(level, format string, fields map[string]string, fallback string) string {
	if strings.TrimSpace(format) == "" {
		if canonicalPrivacy(level) == PrivacyFull {
			if v := fields["subject"]; v != "" {
				return truncateRunes(sanitizeText(v), 200)
			}
		}
		if v := fields["mailbox_label"]; v != "" {
			return truncateRunes(sanitizeText(v), 200)
		}
		return fallback
	}
	out := titlePlaceholderRe.ReplaceAllStringFunc(format, func(m string) string {
		name := m[1 : len(m)-1]
		if v, ok := fields[name]; ok {
			return v
		}
		return ""
	})
	out = sanitizeText(out)
	if out == "" {
		return fallback
	}
	return truncateRunes(out, 200)
}

func renderTelegramAuthFailureTitle(format string, fields map[string]string, locale string) string {
	if strings.TrimSpace(format) != "" {
		out := titlePlaceholderRe.ReplaceAllStringFunc(format, func(m string) string {
			name := m[1 : len(m)-1]
			if v, ok := fields[name]; ok {
				return v
			}
			return ""
		})
		out = sanitizeText(out)
		if out != "" {
			return truncateRunes(out, 200)
		}
	}
	if label := fields["mailbox_label"]; label != "" {
		return truncateRunes(telegramFormatMessage(locale, "authTitleWithMailbox", map[string]string{
			"mailbox": sanitizeText(label),
		}), 200)
	}
	return truncateRunes(telegramPhrase(locale, "authTitle"), 200)
}

func renderTelegramTitle(typ, level, format string, fields map[string]string, locale string) string {
	if typ == EventTypeMailboxAuthFailed {
		return renderTelegramAuthFailureTitle(format, fields, locale)
	}
	return renderTitleLocalized(level, format, fields, telegramPhrase(locale, "newMail"))
}

func telegramAuthFailureBody(fields map[string]string, locale string) string {
	if label := strings.TrimSpace(fields["mailbox_label"]); label != "" {
		return telegramFormatMessage(locale, "authBodyWithMailbox", map[string]string{
			"mailbox": sanitizeText(label),
		})
	}
	return telegramPhrase(locale, "authBody")
}

func buildTelegramPreviewBody(level string, fields map[string]string, locale string) string {
	fromLabel := telegramPhrase(locale, "fromLabel")
	if canonicalPrivacy(level) == PrivacyFull {
		lines := make([]string, 0, 4)
		if v := fields["from"]; v != "" {
			lines = append(lines, fromLabel+": "+v)
		}
		if v := fields["to"]; v != "" {
			lines = append(lines, telegramPhrase(locale, "toLabel")+": "+v)
		}
		if v := fields["body_excerpt"]; v != "" {
			if len(lines) > 0 {
				lines = append(lines, "")
			}
			lines = append(lines, v)
		}
		if len(lines) > 0 {
			return strings.Join(lines, "\n")
		}
		return telegramPhrase(locale, "newMail")
	}
	lines := []string{telegramPhrase(locale, "newMail")}
	if v := fields["from"]; v != "" {
		lines = append(lines, fromLabel+": "+v)
	}
	if v := fields["subject"]; v != "" {
		lines = append(lines, telegramPhrase(locale, "subjectLabel")+": "+v)
	}
	return strings.Join(lines, "\n")
}
