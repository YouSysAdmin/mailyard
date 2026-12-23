// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package database

// UnstorableText reports whether err is Postgres refusing a string for
// its bytes: invalid UTF-8, or the NUL that is valid UTF-8 and refused
// all the same.
func UnstorableText(err error) bool {
	return SQLState(err) == "22021"
}
