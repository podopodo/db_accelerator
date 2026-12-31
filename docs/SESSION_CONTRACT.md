# Session contract

A client of the pooled listener sees one MySQL session that behaves like a direct connection. The accelerator keeps the state of that session; database connections are only borrowed.

## What the accelerator keeps for each client

- Session settings and selected schema, in the order they were made.
- `LAST_INSERT_ID()`.
- The warning list of the last statement.
- Text and parameter types of prepared statements, and long data until it is executed (16 MiB at most).

## When a client gets which connection

1. A statement asks the pool for a connection. The one the client used last is preferred, then one that already has the same settings.
2. If the settings differ, they are applied first. If something would remain from the previous client, the connection is reset with `COM_RESET_CONNECTION`.
3. The response is forwarded.
4. The connection goes back unless the client must hold it. After an insert it stays for up to a millisecond, because a client that goes on at once then needs no extra statement to carry its `LAST_INSERT_ID()` along. This happens only while other connections are free.

A client holds its connection while it has an open transaction, `autocommit=0` work, locked tables, a pending `SET TRANSACTION`, a user variable, a temporary table, a user lock, or other state that cannot be moved. The same is true after it dropped its current schema, until it selects another one. The console lists the reason for each client.

## Rules that never bend

- A statement is sent once. It is never repeated, even when a connection breaks: the database may have carried it out. The only exception is `BEGIN` as long as no other statement followed it, because a transaction that did nothing is gone with its connection.
- A transaction runs on one connection. If that connection is lost, the client gets error 1053 and is disconnected, so the rest of the transaction cannot run by itself.
- A connection whose state is uncertain is closed, never reused.
- State that was lost with a connection is never replaced by a guess. The client is disconnected instead. Applications already handle this, because a direct connection can break in the same way.
- An idle connection in the pool holds no state of any client.

## What is answered before the database was asked

Some answers are known in advance. The client gets them at once, which saves the way to the database.

- **`SET` and `USE` with values the database has accepted before.** They are applied before the next statement. If the database warned when a client with the same settings sent the same `SET`, the client gets the same warnings.
- **`SELECT` of session variables such as `@@SESSION.sql_mode`, if a client with the same settings has asked the same in the last minute.** This covers the variables that applications read when they connect: `sql_mode`, `autocommit`, character sets, `time_zone`, the isolation level, `max_allowed_packet`, `lower_case_table_names` and the version. `read_only`, `hostname` and all others are always read from the database.
- **`COMMIT` and `ROLLBACK` without a transaction.**
- **`BEGIN`, `BEGIN WORK` and `START TRANSACTION`.** The database gets it at the same time. The first statement of the transaction is sent only after the database has confirmed that the transaction began. If it does not, that statement fails, and the client is disconnected. Forms such as `START TRANSACTION READ ONLY` wait for the database.
- **A `PREPARE` that a client with the same settings has sent in the last minute.** The database prepares the statement when it is executed on a connection for the first time. All remembered answers are dropped when a client of this accelerator changes a table. If another program does, two things can differ from a direct connection until the statement runs once: `PREPARE` still describes the old columns, and a dropped table is reported by `EXECUTE` instead of `PREPARE`. The rows and their columns are always the current ones.

If an administrator changes a global variable, clients can get the old value for about half an hour, because a connection in the pool keeps what it started with. Restart the accelerator to apply it at once.

## Can you rely on transactions?

Yes, as much as with a direct connection. The database runs the transaction, with its own locks and isolation levels. The accelerator gives it one connection from `BEGIN` to `COMMIT` or `ROLLBACK` and forwards the database's answer to `COMMIT`.

`bench/compare/ledger` checks this. 100 clients move money between accounts, and at the end the database must agree with what every client was told. On 2026-12-31 it ran for 50 seconds on MySQL 8.4 while connections were killed and servers crashed:

| | Direct | Through the accelerator |
|---|---|---|
| Killed connections | 413 | 403 |
| Crashes | database twice | database twice, accelerator once |
| Confirmed transfers | 44,458 | 56,934 |
| Confirmed transfers that were missing | 0 | 0 |
| Transfers applied in part, or twice, or after an error | 0 | 0 |
| Connection lost during `COMMIT` | 37, of which 30 were saved | 68, of which 52 were saved |

What an application has to know:

- **A connection lost during `COMMIT` leaves the outcome open.** This is so with every database client. The accelerator says it in the error and never guesses. For payments and orders, save a unique number with the transaction, and look it up before trying again.
- **Transactions need connections.** Each open one holds one of `limits.max_upstream_connections`. When long transactions hold all of them, everyone else waits, also for simple reads, and gets error 1040 after `limits.queue_timeout`. In the test above, readers finished about 120 times fewer queries than directly, because 100 writers fought for 50 rows on 50 connections. Keep transactions short, and do not wait for other services inside them.
- **A transaction that a crash interrupts fails**, as it does directly. The application starts it again.

The tests in `internal/gateway/session_integration_test.go` compare the accelerator with a direct connection, and `soak_integration_test.go` checks the rules while connections are killed.
