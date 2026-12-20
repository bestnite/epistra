package api

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"mail/internal/domain"
)

const (
	mailMaxSearchConditions    = 20
	mailMaxSearchConditionsLen = 16384
)

func decodeSearchConditions(raw string) ([]domain.SearchCondition, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if len(s) > mailMaxSearchConditionsLen {
		return nil, domain.ErrInvalid
	}
	var items []domain.SearchCondition
	if err := json.Unmarshal([]byte(s), &items); err != nil {
		return nil, domain.ErrInvalid
	}
	return items, nil
}

func searchConditionTextFields(field string) bool {
	switch field {
	case domain.SearchFieldFrom, domain.SearchFieldTo, domain.SearchFieldCc, domain.SearchFieldSubject, domain.SearchFieldBody:
		return true
	}
	return false
}

func normalizeSearchConditions(items []domain.SearchCondition, allowBody bool, prefix string) ([]domain.SearchCondition, []domain.FieldError) {
	fieldName := prefix + "conditions"
	if len(items) > mailMaxSearchConditions {
		return nil, []domain.FieldError{{Field: fieldName, Message: "too many search conditions"}}
	}
	out := make([]domain.SearchCondition, 0, len(items))
	var fields []domain.FieldError
	for i, raw := range items {
		cond := domain.SearchCondition{
			Field: strings.ToLower(strings.TrimSpace(raw.Field)),
			Op:    strings.ToLower(strings.TrimSpace(raw.Op)),
			Value: strings.TrimSpace(raw.Value),
		}
		itemField := fieldName + "[" + strconv.Itoa(i) + "]"
		validField := true
		switch cond.Field {
		case domain.SearchFieldFrom, domain.SearchFieldTo, domain.SearchFieldCc, domain.SearchFieldSubject:
		case domain.SearchFieldBody:
			if !allowBody {
				fields = append(fields, domain.FieldError{Field: itemField, Message: "body search is not available in local search"})
				validField = false
			}
		case domain.SearchFieldDate, domain.SearchFieldSize,
			domain.SearchFieldUnread, domain.SearchFieldFlagged, domain.SearchFieldAttachment:
		default:
			fields = append(fields, domain.FieldError{Field: itemField, Message: "search field is invalid"})
			validField = false
		}
		if !validField {
			continue
		}
		if searchConditionTextFields(cond.Field) {
			switch cond.Op {
			case domain.SearchOpContains, domain.SearchOpNotContains,
				domain.SearchOpEquals, domain.SearchOpNotEquals,
				domain.SearchOpBeginsWith, domain.SearchOpEndsWith:
			default:
				fields = append(fields, domain.FieldError{Field: itemField, Message: "operator is invalid for this field"})
				continue
			}
			if cond.Value == "" {
				fields = append(fields, domain.FieldError{Field: itemField, Message: "value is required"})
				continue
			}
			if len(cond.Value) > mailMaxQueryLen || mailHasControl(cond.Value) {
				fields = append(fields, domain.FieldError{Field: itemField, Message: "value is invalid"})
				continue
			}
		} else if cond.Field == domain.SearchFieldDate {
			switch cond.Op {
			case domain.SearchOpBefore, domain.SearchOpAfter:
			default:
				fields = append(fields, domain.FieldError{Field: itemField, Message: "operator is invalid for this field"})
				continue
			}
			day, err := domain.SearchConditionDay(cond.Value)
			if err != nil {
				fields = append(fields, domain.FieldError{Field: itemField, Message: "value must be a date"})
				continue
			}
			cond.Value = day.Format("2006-01-02")
		} else if cond.Field == domain.SearchFieldSize {
			switch cond.Op {
			case domain.SearchOpLarger, domain.SearchOpSmaller:
			default:
				fields = append(fields, domain.FieldError{Field: itemField, Message: "operator is invalid for this field"})
				continue
			}
			n, err := domain.SearchConditionBytes(cond.Value)
			if err != nil || n > 1<<50 {
				fields = append(fields, domain.FieldError{Field: itemField, Message: "value must be a positive byte count"})
				continue
			}
			cond.Value = strconv.FormatInt(n, 10)
		} else {
			switch cond.Op {
			case domain.SearchOpIs, domain.SearchOpIsNot:
			default:
				fields = append(fields, domain.FieldError{Field: itemField, Message: "operator is invalid for this field"})
				continue
			}
			cond.Value = ""
		}
		out = append(out, cond)
	}
	if len(fields) > 0 {
		return nil, fields
	}
	return out, nil
}

func searchConditionsHaveBody(items []domain.SearchCondition) bool {
	for _, cond := range items {
		if cond.Field == domain.SearchFieldBody {
			return true
		}
	}
	return false
}

func addUnsupportedUnique(items []string, value string) []string {
	for _, item := range items {
		if item == value {
			return items
		}
	}
	return append(items, value)
}

func conditionDayStart(value string) (time.Time, bool) {
	day, err := domain.SearchConditionDay(value)
	if err != nil {
		return time.Time{}, false
	}
	return day, true
}
