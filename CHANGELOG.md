# Changelog

All notable changes will be recorded here.

## Unreleased

The pooled gateway was rebuilt. Applications can now use it unchanged.

### Fixed

- Results are forwarded byte for byte. Before, values, types and warnings could change on the way.
- One client can no longer see settings, warnings, `LAST_INSERT_ID()` or temporary state of another.
- A statement no longer causes about 20 more on the database. Now it is exactly one.
- A lost connection never leads to a repeated statement, a transaction applied in part, or a wrong `LAST_INSERT_ID()`.
- Clients that leave free their connection and cancel their statement at once.
- Docker Compose published both ports on every network interface. They are now published on loopback.
- When the database accepts no more connections, statements share the open ones instead of failing.
- Logins fail while the database is unreachable or out of connections, as they do without the accelerator. Before, the login worked and the first statement failed, and WordPress then sent visitors to its installation page.
- `SELECT FOUND_ROWS()` works as a prepared statement, as PHP sends it.
- Answers that MariaDB does not give itself carry its status flag for `ANSI_QUOTES`.
- A prepared statement keeps the schema, `sql_mode` and character set it was prepared with. After `USE`, it could run on the tables of the new schema.
- After a restart of the database, all clients could wait 3 to 4 seconds longer than necessary for one connection attempt or name lookup that got no answer. A new attempt is now made beside it every half second, and logins no longer wait for a check of the database that runs once a minute.
- After `DROP DATABASE` of the current schema, a client can go on, for example with `CREATE DATABASE`. Every statement failed until it selected another schema.
- All long parameter data of a client counts towards one limit of 64 MiB.

### Added

- Session settings, every schema, prepared statements on any connection, stored procedures with several results, user variables, temporary tables, locks, cursors and `COM_CHANGE_USER`.
- Tested with PHP (PDO, mysqli), Node.js (`mysql`, `mysql2`, `mariadb`), Python (PyMySQL, MySQL Connector) and Go drivers.
- Database restarts of up to 80% of `limits.queue_timeout` (8 seconds by default) only delay statements. The accelerator starts before the database and drains cleanly at shutdown.
- `limits.queue_timeout`, `limits.statement_timeout` and `limits.client_idle_timeout`.
- `server.low_latency`, on by default: on Linux, idle processors look for the answers of small statements instead of sleeping until they arrive.
- New console with live health, a map of connections, charts for up to one hour, statement statistics, a client list with a disconnect action, events, and connection snippets.
- Prometheus metrics at `/metrics`, and `/api/v1/series`, `/statements`, `/sessions` and `/events`.
- A soak test with injected faults.
- `bench/compare`: a comparison in Docker of latency, traffic without errors and transactions, with and without the accelerator, using WordPress, BookStack, sysbench and TPC-C.

### Changed

- Statements pass faster. The accelerator uses only as many processors as the load needs and stays within the CPU limit of its container, which it exceeded before and was then stopped by the kernel several times per second.
- A repeated `PREPARE` is answered from memory, `BEGIN` does not wait for the database, and `LAST_INSERT_ID()` needs no extra statement while a client goes on without a pause. The settings that applications such as WordPress make each time they connect no longer reach the database when nothing changes. [What this means for a client](docs/SESSION_CONTRACT.md#what-is-answered-before-the-database-was-asked).
- `config init` and the example configuration use `pooled` mode.
- `limits.max_upstream_connections` is 50 by default instead of 200, which was more than MySQL and MariaDB allow by default.
- Without an admin token the console answers only local requests, and `server.admin_listen` must be a loopback address.
- `LOAD_FILE()` is refused like other file access.
- Release builds use a current Go toolchain with its security fixes.

## Before the rebuild

### Added

- Product, architecture, atomicity, GUI, and executable delivery plans.
- Foundation Go module and package boundaries.
- Strict configuration, secret handling, lifecycle, health endpoints, and CLI commands.
- MySQL packet framing, bounded listener, protocol-v10 handshake parsing, and negotiated session state.
- Direct MySQL/MariaDB upstream diagnostics with TLS policies and categorized failures.
- Transparent bounded MySQL/MariaDB TCP relay compatible with native clients.
- Experimental protocol-aware pooled gateway for conservative MySQL text queries.
- Transaction pinning with upstream-confirmed commit and automatic rollback on disconnect.
- Bounded upstream admission with live logical, physical, waiting, and pinned-work metrics.
- MariaDB integration coverage for DDL, reads, writes, commit, rollback, and 64:1 logical-to-physical fan-in under a small autocommit workload.
- Admin-token login with an HTTP-only same-site session cookie, logout, and per-client login throttling.
- Embedded responsive operations dashboard and live read-only runtime API.
- Relay traffic, connection-pressure, upstream-health, and build metrics.
- Environment-gated native-driver integration coverage through the relay.
- Public-repository documentation, experimental warnings, security and support policies, and MIT licensing.

### Changed

- Go module path set to `github.com/podopodo/db_accelerator`.
- Replaced the competition dashboard prototype with a dense four-view operations console.
- Made dashboard capability language and connection topology reflect transparent versus pooled runtime mode.
- Added live pressure history, runtime activity, capability boundaries, keyboard navigation, and responsive priority reflow.
- Embedded Bricolage Grotesque, Lora, and IBM Plex Mono so the packaged interface has no font CDN dependency.
