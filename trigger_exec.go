package sqlite

import (
	"errors"
	"fmt"
	"strings"
)

var errTriggerIgnore = errors.New("trigger ignore")

type raiseError struct {
	action string
	msg    string
}

func (e *raiseError) Error() string {
	if e.msg == "" {
		return fmt.Sprintf("RAISE(%s)", e.action)
	}
	return e.msg
}

func (t *Tx) execTriggerStmt(stmt string) error {
	s := strings.TrimSpace(stmt)
	upper := strings.ToUpper(s)
	if strings.HasPrefix(upper, "RAISE") || strings.HasPrefix(upper, "SELECT RAISE") {
		action, msg, err := parseRaise(s)
		if err != nil {
			return err
		}
		switch action {
		case "IGNORE":
			return errTriggerIgnore
		case "ABORT", "FAIL", "ROLLBACK":
			return fmt.Errorf("%w: %s", ErrConstraint, msg)
		default:
			return fmt.Errorf("%w: RAISE(%s)", ErrUnsupported, action)
		}
	}
	if strings.HasPrefix(upper, "SELECT") {
		rows, err := t.Query(s)
		if err != nil {
			return err
		}
		for rows.Next() {
		}
		return rows.Close()
	}
	_, err := t.Exec(s)
	return err
}

func parseRaise(s string) (action, msg string, err error) {
	i := strings.Index(strings.ToUpper(s), "RAISE")
	if i < 0 {
		return "", "", fmt.Errorf("%w: expected RAISE", ErrSyntax)
	}
	i = skipSpace(s, i+5)
	if i >= len(s) || s[i] != '(' {
		return "", "", fmt.Errorf("%w: expected ( after RAISE", ErrSyntax)
	}
	body, _, err := scanParen(s, i)
	if err != nil {
		return "", "", err
	}
	parts := splitTopLevel(body)
	if len(parts) == 0 {
		return "", "", fmt.Errorf("%w: empty RAISE", ErrSyntax)
	}
	action = strings.ToUpper(strings.TrimSpace(parts[0]))
	if len(parts) > 1 {
		v, _, e := parseLiteral(strings.TrimSpace(parts[1]))
		if e != nil {
			return "", "", e
		}
		switch v.Kind {
		case KindText:
			msg = string(v.Bytes)
		case KindInt:
			msg = fmt.Sprintf("%d", v.Int)
		case KindFloat:
			msg = fmt.Sprintf("%g", v.Float)
		}
	}
	if msg == "" {
		msg = "RAISE(" + action + ")"
	}
	return action, msg, nil
}

func (db *DB) SetRecursiveTriggers(on bool) { db.recursiveTriggers = on }
