# Compatibility policy

## Support levels

- `supported`: differential, transaction, reconnect, and workload gates pass.
- `supported-pinned`: feature works but keeps one upstream connection.
- `degraded`: behavior is documented and loses acceleration without losing correctness.
- `unsupported`: accelerator refuses setup or command with a clear reason.

## First server matrix to prove

Pinned on 2026-07-18:

- MySQL 8.4.10 LTS: primary current target.
- MySQL 8.0.46: legacy and end-of-life compatibility target because existing projects still use it.
- MariaDB 11.4.12 LTS: primary current target.
- MariaDB 10.11.18 LTS: legacy supported-series target.

Sources:

- `https://dev.mysql.com/doc/relnotes/mysql/8.4/en/`
- `https://dev.mysql.com/doc/relnotes/mysql/8.0/en/`
- `https://mariadb.org/mariadb/all-releases/`
- `https://mariadb.org/about/`

Patch targets are refreshed before each release candidate. A new patch is not supported until its matrix cell passes.

## Current evidence

Every combination below was run directly and through the pooled listener, and gave the same results. "Features" are inserts with generated ids, all column types, nulls, transactions and rollback, duplicate-key errors, session settings, stored procedures with several results, prepared statements, cursors, unbuffered reads, warnings, pings, `change_user` and persistent connections, as far as the driver has them. TLS from client to accelerator is tested with the Go driver.

| Client | Version | MySQL 8.4 | MariaDB 11.7.2 |
|---|---|---|---|
| PHP PDO and mysqli (mysqlnd), as used by Laravel and WordPress | PHP 8.4.16 | Pass | Pass |
| Node.js `mysql2` | 3.27.0 | Pass | Pass |
| Node.js `mariadb` | 3.5.6 | Pass | Pass |
| Node.js `mysql` | 2.18.1 | Pass; it cannot log in to MySQL 8.4 directly | Pass |
| Python `PyMySQL` | 1.2.4 | Pass | Pass |
| Python `mysql-connector-python`, pure and C | 26.10.0 | Pass | Pass |

These runs were made by hand on 2026-12-30 on Windows. Java has not been tested.

The Go integration tests use `go-sql-driver/mysql` 1.9.3 and a raw protocol client. They compare responses byte for byte, move prepared statements between connections, kill connections, and stop the database. They pass on MySQL 8.0 and 8.4 and on MariaDB 10.11 and 11.7. CI runs them on MySQL 8.0 and 8.4 and on MariaDB 10.11 and 11.4.

On 2026-12-30 the soak test ran for 8 minutes on MySQL 8.4 and on MariaDB 11.7: 1.3 million checked steps with 6,639 killed connections, no wrong answer, no partial transaction, and no growth in memory or goroutines.

### Applications

On 2026-12-30 two existing applications ran in Docker, each once directly and once through the accelerator on the same database:

| Application | Database | Result through the accelerator |
|---|---|---|
| WordPress on PHP 8.2 (official image, theme test data) | MySQL 8.4 | Installation, import, login, publishing, uploads, comments, users and search work. The 91 compared pages are the same as with a direct connection, apart from one that shows how many seconds ago it was published. |
| BookStack on Laravel, PHP 8.5; sessions, cache and queue in the database | MariaDB 11.8 | All migrations, login, books, pages, comments, users and search work. 157 of 161 compared pages are the same. The other 4 list search results of equal rank, whose order also changes between two direct requests. |

Not tested yet: MySQL 9.x, managed services such as RDS or Aurora, and Galera clusters. Expect them to work, and test your application before relying on it.

## Operating-system matrix

- Linux amd64: primary production build and test target.
- Linux arm64: production cross-build and later integration target.
- Windows amd64: supported development and test target.
- macOS: development build target after V0 protocol proof.

Protocol features:

- TLS handshake and selected authentication plugins.
- Text queries.
- Binary prepared statements.
- Transactions and savepoints.
- Multi-results where negotiated.
- Errors, warnings, affected rows, and insert ID.
- Unicode, decimal, temporal, JSON, blob, and null values.
- Large streamed results.

Exact versions become release facts only after automated matrix runs. An untested cell is not supported.
