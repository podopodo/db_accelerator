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
4. The connection goes back unless the client must hold it.

A client holds its connection while it has an open transaction, `autocommit=0` work, locked tables, a pending `SET TRANSACTION`, a user variable, a temporary table, a user lock, or other state that cannot be moved. The console lists the reason for each client.

## Rules that never bend

- A statement is sent once. It is never repeated, even when a connection breaks: the database may have carried it out.
- A transaction runs on one connection. If that connection is lost, the client gets error 1053 and is disconnected, so the rest of the transaction cannot run by itself.
- A connection whose state is uncertain is closed, never reused.
- State that was lost with a connection is never replaced by a guess. The client is disconnected instead. Applications already handle this, because a direct connection can break in the same way.
- An idle connection in the pool holds no state of any client.

## Can you rely on transactions?

Yes, as much as with a direct connection. The database runs the transaction, with its own locks and isolation levels. The accelerator gives it one connection from `BEGIN` to `COMMIT` or `ROLLBACK` and forwards the database's answer to `COMMIT`.

`bench/compare/ledger` checks this. 100 clients move money between accounts, and at the end the database must agree with what every client was told. On 2026-12-31 it ran for 50 seconds on MySQL 8.4 while connections were killed and servers crashed:

| | Direct | Through the accelerator |
|---|---|---|
| Killed connections | 411 | 402 |
| Crashes | database twice | database twice, accelerator once |
| Confirmed transfers | 43,017 | 60,902 |
| Confirmed transfers that were missing | 0 | 0 |
| Transfers applied in part, or twice, or after an error | 0 | 0 |
| Connection lost during `COMMIT` | 27, of which 21 were saved | 66, of which 55 were saved |

What an application has to know:

- **A connection lost during `COMMIT` leaves the outcome open.** This is so with every database client. The accelerator says it in the error and never guesses. For payments and orders, save a unique number with the transaction, and look it up before trying again.
- **Transactions need connections.** Each open one holds one of `limits.max_upstream_connections`. When long transactions hold all of them, everyone else waits, also for simple reads, and gets error 1040 after `limits.queue_timeout`. In the test above, readers finished about 85 times fewer queries than directly, because 100 writers fought for 50 rows on 50 connections. Keep transactions short, and do not wait for other services inside them.
- **A transaction that a crash interrupts fails**, as it does directly. The application starts it again.

The tests in `internal/gateway/session_integration_test.go` compare the accelerator with a direct connection, and `soak_integration_test.go` checks the rules while connections are killed.
