// Package sqlscan tells the gateway what connection-local state one client
// statement reads or creates, so that statements from many clients can share a
// few database connections safely.
//
// It is a tokenizer and a conservative classifier, not a SQL parser. It follows
// the lexer rules of MySQL 8.4 and MariaDB 11.7 and checks no grammar: a
// statement with a syntax error may be classified and is then rejected by the
// server. When it is unsure whether state is created it reports a Pin, and when
// it is unsure what a statement does it refuses it.
//
// Version-dependent comments are SQL on some servers and comments on others.
// Scan classifies every reading a server can choose and combines the results.
//
// Limits a caller has to know:
//
//   - State touched inside the server is invisible: a stored function, view,
//     generated column or trigger can take a user lock or set a user variable
//     while the client statement is a plain SELECT or INSERT.
//   - Text given to PREPARE and EXECUTE IMMEDIATE is not scanned. These
//     statements are pinned, but the prepared text can be anything, including
//     statements that Scan refuses.
//   - Options must describe the session the statement will run in. Backslash
//     and double quote change meaning with sql_mode.
//   - A SET inside a version comment is reported even if this server skips it.
//     Replaying such a setting without the comment can then fail.
//   - SHOW STATUS and SHOW PROFILES are plain reads, but part of what they show
//     describes only the connection that runs them.
//   - A pinned SET of character_set_client from a variable is accepted, because
//     every mysqldump file ends with one. Its new value is not known here.
package sqlscan
