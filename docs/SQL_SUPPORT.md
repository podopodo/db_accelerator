# What works through the pooled listener

In `pooled` mode many clients share a few database connections. Every statement is read before it runs, and falls into one of three groups:

1. It runs on any free connection. This is the normal case.
2. It creates state that only one connection has. The client holds that connection until the state is gone.
3. It could affect other clients, or its effect cannot be known. It is refused with a normal MySQL error. Nothing is sent to the database.

Results are forwarded byte for byte, so types, lengths, charsets, warnings and error numbers are the ones your database sent.

## Statements

| Statement | Behavior |
|---|---|
| `SELECT`, `WITH`, `TABLE`, `VALUES`, `SHOW`, `DESCRIBE`, `EXPLAIN` | Any connection |
| `INSERT`, `UPDATE`, `DELETE`, `REPLACE`, also with `RETURNING` | Any connection. `LAST_INSERT_ID()` stays with the client |
| `CREATE`, `ALTER`, `DROP`, `TRUNCATE`, `RENAME`, `ANALYZE`, `OPTIMIZE`, `CHECK`, `REPAIR` | Any connection. After dropping its current schema, the client holds the connection until it selects another one |
| `BEGIN`, `START TRANSACTION`, `COMMIT`, `ROLLBACK`, savepoints, `SET autocommit` | The client holds one connection while the transaction is open |
| `SET` of session settings such as `NAMES`, `sql_mode`, `time_zone`, `SESSION TRANSACTION` | Remembered for the client and applied to each connection it gets. Repeating a known setting costs no database round trip |
| `USE`, schema at login, `COM_INIT_DB` | Remembered for the client |
| Prepared statements, long data, read-only cursors | Any connection; prepared again where needed, in the schema and with the `sql_mode` and character set of the first time. After a change of these, a statement that also reads `ROW_COUNT()`, `FOUND_ROWS()` or `@@warning_count` can get error 1235 and must be prepared again |
| `CALL`, multiple result sets | Works. The client holds the connection afterwards, because a procedure can leave state behind |
| User variables (`@x`), temporary tables, `GET_LOCK()`, `LOCK TABLES`, `PREPARE` in SQL, `HANDLER`, `CONNECTION_ID()` | Work. The client holds its connection until it disconnects or resets the session; after `LOCK TABLES` until `UNLOCK TABLES` |
| `SHOW WARNINGS`, `FOUND_ROWS()`, `ROW_COUNT()` in the usual place directly after a statement | Work |
| `COM_CHANGE_USER`, `COM_RESET_CONNECTION`, `COM_PING` | Work |

## Refused

| Statement | Why | Error |
|---|---|---|
| Several statements in one query | One client could hide a second statement behind a harmless first one | 1235 |
| `LOAD DATA`, `LOAD_FILE()`, `SELECT ... INTO OUTFILE`, `INTO DUMPFILE` | Files on the database server or the client | 1235 |
| `SET GLOBAL`, `SET PERSIST`, `SET PASSWORD` | Changes the server for everyone | 1235 |
| `KILL`, `FLUSH`, `SHUTDOWN`, replication, plugins and other server administration | The connection id a client knows is not the one the database uses; the rest affects everyone | 1235 |
| Client character sets that can hide a quote, such as `gbk`, `big5`, `sjis` | The text cannot be read safely | 1115 |
| MariaDB `SET STATEMENT ... FOR`, `BEGIN NOT ATOMIC`, `LASTVAL()`, `@@last_gtid` | The effect on the connection is not known | 1064 or 1235 |
| Unknown or misspelled statements | Same number a database uses for a syntax error | 1064 |

Run administrative work directly on the database. An application that needs a refused feature can use `transparent` mode, which gives every client its own database connection and forwards everything.

## Known limits

- State that a stored function, trigger or view creates inside an ordinary `SELECT` or `INSERT` (for example a user variable or `GET_LOCK()`) is not visible to the accelerator. The next client on that connection could see it. Avoid such functions, or call them through `CALL`.
- `SHOW STATUS` and `SHOW PROFILES` show the shared connection, not the client.
- All clients use one database account. Its privileges are what every client can do. Give it only what the application needs, without `SUPER`, `FILE` or `PROCESS`.
