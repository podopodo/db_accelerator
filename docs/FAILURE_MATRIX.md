# Failure and recovery matrix

Status: revised for the pooled gateway

## Failure behavior

F01 to F10, F19 and F20 describe the current build and are covered by tests. The rows about caching, binlog and the V2 journal describe planned features.

| ID | Failure point | Client result | Business-data rule | Accelerator state | Recovery |
|---|---|---|---|---|---|
| F01 | Invalid config before start | Process exits nonzero. | No database work. | Never ready. | Correct config and restart. |
| F02 | A listener cannot bind | Process exits nonzero. | No database work. | Failed. | Free or change address. |
| F03 | Database unreachable for up to 80% of `limits.queue_timeout`, 8 seconds by default (restart, failover, short network loss) | Statements that were not sent yet wait and then run. | Nothing was sent, so nothing can happen twice. | Ready. | Automatic; one request at a time tries to reconnect. |
| F03b | Database unreachable for longer | Error 1053 at once, then the client is disconnected. Logins fail with the same error, as they do without the accelerator. | No local write success. | The console and `/metrics` report it. `/readyz` stays positive, because restarting the accelerator would not help. | Automatic. The first statement that gets through ends the outage. |
| F03c | Database unreachable when the accelerator starts | It starts and refuses clients until the database answers. | No database work. | The console and `/metrics` report it. | Automatic. |
| F04 | Client disconnects while its statement waits | The wait is cancelled. | No database work. | Ready. | None. |
| F05 | Client disconnects while its statement runs | The statement is cancelled on the database with `KILL QUERY`, and the connection is closed. | As with a direct connection. | Ready. | None. |
| F06 | Client disconnects inside a transaction | Connection fails. | The transaction is rolled back at once. | Ready. | Client starts a new transaction. |
| F07 | Database error before `COMMIT` | The database's error, unchanged. | The transaction stays open or is rolled back, as the database reports. | Ready. | Application decides. |
| F08 | Deadlock or lock timeout | The database's error, unchanged. | The database rolls back. Nothing is repeated. | Ready. | Application decides. |
| F09 | Database connection lost while a statement or `COMMIT` runs | Error 1053, "its outcome is unknown", then the client is disconnected if state was lost. | Never guessed, never repeated. | The connection is closed, and all idle connections are checked before reuse. | Application checks the outcome, as with a direct connection. |
| F09b | No connection becomes free within `limits.queue_timeout`, or the queue is full | Error 1040, which drivers treat as "too many connections", then the client is disconnected. For 5 seconds after that, logins also wait for a free connection and fail with 1040. | Nothing was sent. | Ready; the console reports refusals. | Find slow statements and long transactions. |
| F09d | The database accepts no more connections (`max_connections` or a limit of the account) | Statements share the connections that are open. Error 1040 only if there is none, or after `limits.queue_timeout`. | Nothing was sent. | Ready; the console names the cause. | Lower `limits.max_upstream_connections`, or raise the limit of the database. |
| F09c | Statement exceeds `limits.statement_timeout` | Error 3024. | The statement is cancelled on the database. | Ready. | Application decides. |
| F10 | Accelerator killed before `COMMIT` | Connection lost. | The database rolls back when the connection closes. | Restarting. | Client reconnects. |
| F11 | Accelerator killed after upstream COMMIT before response | Connection lost and unknown outcome. | Committed data remains atomic. | Restarting. | V2 journal resolves identified operation; plain client reconciles. |
| F12 | Accelerator killed after COMMIT before cache invalidation response barrier | Connection lost. | RAM cache dies with process; restart is cold. | Restarting. | Rebuild catalog/CDC before cache readiness. |
| F13 | Cache memory limit reached | Direct read or bounded admission rejection. | Database remains authority. | Ready with cache pressure. | Evict or disable cache. |
| F14 | Process memory pressure | Optional cache disabled, then excess work rejected. | No unbounded queue. | Degraded. | Reduce load or adjust measured limits. |
| F15 | Disk full | Optional history stops; required-state failures block unsafe readiness. | No local write success exists. | Degraded or failed. | Free verified data; restart checks. |
| F16 | Binlog stream disconnects | Strict cache stops before another unsafe hit. | Direct database reads remain available. | CDC unsafe. | Resume from verified position or cold reset. |
| F17 | Binlog position purged or source changes | Strict cache disabled and cleared. | No stale-cache promise. | CDC unsafe. | Full rescan and fresh position. |
| F18 | Schema changes during acceleration | Affected cache pauses and invalidates. | Direct SQL remains authority. | Partially degraded. | Rescan and reclassify. |
| F19 | Resetting a connection for the next client fails | None; the statement gets another connection. Nothing was sent yet. | The connection is closed. | Ready. | Automatic. |
| F20 | `server.shutdown_timeout` expires before open transactions end | Process exits nonzero after closing the remaining clients. | No false success; in-flight plain outcome follows connection semantics. | Failed/stopped. | Inspect diagnostics before restart. |
| F21 | V2 journal unavailable | Identified operation rejected before business DML. | Plain gateway may continue. | Atomic extension not ready. | Repair journal and permissions. |
| F22 | Concurrent same V2 operation ID | One unique claim wins. | At most one committed certified effect inside retention window. | Ready. | Other callers receive stored result. |
| F23 | Same V2 ID with different payload | Permanent conflict error. | Different payload never executes under that identity. | Ready with security/audit event. | Caller fixes ID misuse. |
| F24 | Journal retention deletes old ID | Explicit guarantee-expired result. | ID may no longer deduplicate after boundary. | Ready. | Caller must use policy-sized retention. |
| F25 | Clock moves backward or forward | Durations use monotonic time where available; wall timestamps may jump. | Transaction correctness never depends on local wall clock. | Ready with clock warning if material. | Correct host time. |

## Invariant-to-test map

| System invariant | Planned proof IDs |
|---|---|
| MySQL is sole data authority. | F03, F10–F15, F21. |
| No write success before upstream success. | F03, F07–F12, F20. |
| One client transaction uses one pinned upstream connection. | F06–F12, transaction trace test. |
| Accelerator never splits one transaction. | F07–F12, account-conservation test. |
| Unknown SQL is never cached. | Classifier fuzz and direct-path differential test. |
| Transaction reads never use shared cache. | Transaction cache spy test. |
| Cache invalidation precedes success release. | F12, concurrent reader/writer barrier test. |
| Uncertain cleanup destroys connection. | F05, F09, F19. |
| Overload is bounded. | F04, F13, F14, F20, 50x overload workload. |
| V2 journal and DML use one transaction. | F21–F24, journal-business invariant test. |

## Required fault-injection hooks

Later code adds deterministic hooks before and after:

- Packet read and decode.
- Admission and dispatch.
- Pool checkout and reset.
- Upstream write and response read.
- Transaction begin, DML, journal write, COMMIT send, COMMIT response, and invalidation barrier.
- CDC event receipt and position persistence.
- Config and local-state migration writes.

Every injected failure records a seed and event trace.
