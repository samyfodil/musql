package engine

import (
	"slices"
	"strings"
)

// StartsNoMainTransaction reports that sqlText, which ended with failed, has C
// start no transaction on main: it codes no OP_Transaction there
// (sqlite3CodeVerifySchema, build.c) and no error makes it check the cookies
// (schemaIsValid, prepare.c). verified is what the statement checks: what its
// programs opened as they started (CookieTrace), and for one that opens no
// cursor what the rules ported from C's call sites give (CookiesVerified).
// known says it was followed from before it ran. sure is false when what it
// checks is not known.
func (db *DB) StartsNoMainTransaction(sqlText string, failed error, verified CookieVerdict, known bool) (none, sure bool) {
	if none, decided := mainTxnByKind(sqlText, failed); decided {
		return none, true
	}
	if !known {
		return false, true
	}
	main := slices.Contains(verified.Sure, "main") || slices.Contains(verified.Maybe, "main")
	return !main && !verified.All, main || !verified.All
}

// mainTxnByKind answers for the statements whose kind or error decides it.
func mainTxnByKind(sqlText string, failed error) (none, decided bool) {
	toks, err := lex(strings.TrimSpace(sqlText))
	if err != nil || len(toks) == 0 {
		return false, true
	}
	if failed != nil {
		switch CookieCheckOfError(sqlText, failed) {
		case CookieErrAll:
			return false, true
		case CookieErrPrepare:
			return true, true
		}
	}
	if IsExplainStatement(sqlText) {
		return true, true
	}
	if stmt, err := ParsePragma(sqlText); err == nil {
		switch {
		case isTempSchemaQualifier(stmt.Schema):
			return true, true
		case stmt.HasValue && (stmt.Name == "auto_vacuum" || stmt.Name == "journal_mode"):
			return false, true
		}
		return mainReadTxnPragmaNo[stmt.Name] || unknownPragmaIsNoop(stmt.Name), true
	}
	switch {
	case toks[0].isKw("BEGIN"):
		return len(toks) < 2 || !toks[1].isKw("IMMEDIATE") && !toks[1].isKw("EXCLUSIVE"), true
	case toks[0].isKw("COMMIT"), toks[0].isKw("END"), toks[0].isKw("ROLLBACK"), toks[0].isKw("SAVEPOINT"),
		toks[0].isKw("RELEASE"), toks[0].isKw("ATTACH"), toks[0].isKw("DETACH"):
		return true, true
	case toks[0].isKw("VACUUM"):
		return len(toks) > 1 && isTempSchemaQualifier(toks[1].text), true
	}
	return false, false
}
