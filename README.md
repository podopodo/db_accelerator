# Database Accelerator

[![CI](https://github.com/podopodo/db_accelerator/actions/workflows/ci.yml/badge.svg)](https://github.com/podopodo/db_accelerator/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-2f855a.svg)](LICENSE)
[![Status: beta](https://img.shields.io/badge/status-beta-865900.svg)](#database-accelerator)

![Database Accelerator: 64 clients through 8 database connections](docs/assets/social-card.png)

Database Accelerator sits between your application and one MySQL or MariaDB server. Many clients share a few database connections, so a busy Laravel or WordPress site no longer runs into `Too many connections`. The application changes only its host, port and login. Everything is one Go binary with a built-in console.

> [!WARNING]
> This is a beta. It passes its correctness, failure and driver tests, but it has not carried production traffic for a long time yet. Try it in front of a copy of your application first, and keep the old connection settings at hand.

## What it does

- **Shares connections.** A client uses a database connection only while a statement runs or a transaction is open. Hundreds of idle PHP workers need none.
- **Behaves like the database.** Responses are forwarded byte for byte. Session settings, `LAST_INSERT_ID()`, warnings, transactions, prepared statements and stored procedures follow the client, not the connection.
- **Absorbs peaks.** When every connection is busy, statements wait in a bounded queue. When the wait gets too long, the client gets a clear error.
- **Survives restarts.** A database restart of up to 8 seconds only delays new statements. After that, clients get errors at once until the database is back.
- **Shows what happens.** The console names the slowest statements, who holds connections and why, and what to do about it. Prometheus can read the same numbers.

It is not a database, replica, cache or write queue. A write succeeds only after the database confirmed it, and no statement is ever sent twice. Read caching is planned, not built.

### What it costs

Each statement takes one more network hop. On one Windows machine with a local MariaDB, `SELECT 1` took 50 µs directly and 108 µs through the accelerator. A single fast client is therefore slower. You gain when connections are the bottleneck: when many processes connect for every request, or when the server runs out of connections. In a test with 20 visitors, WordPress was as fast as before and opened 30 connections instead of 1,270. BookStack, a Laravel application with many small statements, served about 14% fewer pages. See [benchmarks](docs/BENCHMARKING.md).

## Two modes

| | `pooled` | `transparent` |
|---|---|---|
| Database connections | Shared by all clients | One for each client |
| Login | The accelerator's own user and password | The database's |
| SQL | Everything an application normally uses; [some statements are refused](docs/SQL_SUPPORT.md) | Everything |
| Statement statistics, client list | Yes | No |

Use `pooled`. `transparent` is there for an application that needs a refused feature.

All clients of a pooled accelerator use one database account. Run one accelerator for each application, not one for applications that must not see each other's data.

## Start

1. Write a configuration file:

   ```text
   accelerator config init --output accelerator.yaml
   ```

2. Fill in the database in `upstream`, set `enabled: true`, and set the secrets in the environment. The client password is a new one for your application, with at least 12 characters. The admin token has at least 16.

   ```text
   DBA_UPSTREAM_PASSWORD=...
   DBA_CLIENT_PASSWORD=...
   DBA_ADMIN_TOKEN=...
   ```

3. Check it, then start:

   ```text
   accelerator doctor --config accelerator.yaml
   accelerator serve --config accelerator.yaml
   ```

4. Point the application at `127.0.0.1:3307` with user `accelerator` and the client password. The console's Setup page has ready snippets for Laravel, WordPress, PDO, Node.js and the command line.

5. Open `http://127.0.0.1:9090/` and sign in with the admin token.

Both listeners accept only local connections by default. See [deployment](docs/DEPLOYMENT.md) before you change that, and for Docker and choosing limits.

## Build and test

Requires Go 1.23 or newer. Go downloads the toolchain named in `go.mod` when yours is older.

```text
git clone https://github.com/podopodo/db_accelerator.git
cd db_accelerator
go test ./...
go build ./cmd/accelerator
```

Full local gates:

- Windows: `scripts/check.ps1`
- Linux/macOS: `sh scripts/check.sh`

## Commands

```text
accelerator config init --output accelerator.yaml
accelerator config validate --config accelerator.yaml
accelerator doctor --config accelerator.yaml
accelerator serve --config accelerator.yaml
accelerator benchmark --config accelerator.yaml
accelerator healthcheck --url http://127.0.0.1:9090/readyz
accelerator version
```

## Releases

GitHub Actions builds release archives for Windows amd64, Linux amd64, and macOS Darwin arm64. Tags encode confidence: `-experimental.N`, `-beta.N`, `-rc.N`, then V1+ stable. Stable publication is blocked until the matching delivery gate is checked. See [release policy](docs/RELEASING.md).

## Documentation

- [Supported SQL](docs/SQL_SUPPORT.md)
- [Session contract](docs/SESSION_CONTRACT.md)
- [Failures and recovery](docs/FAILURE_MATRIX.md)
- [Product contract](docs/PRODUCT_REQUIREMENTS.md)
- [Atomicity contract](plans/ATOMICITY_CONTRACT.md)
- [Compatibility policy](docs/COMPATIBILITY.md)
- [Security policy](SECURITY.md)
- [Threat model](docs/THREAT_MODEL.md)
- [Testing policy](docs/TESTING.md)
- [Benchmark method and evidence](docs/BENCHMARKING.md)
- [Deployment](docs/DEPLOYMENT.md)
- [Release confidence policy](docs/RELEASING.md)
- [GUI quality contract](plans/GUI_QUALITY_CONTRACT.md)
- [Support policy](SUPPORT.md)
- [Contributing](CONTRIBUTING.md)

## OpenAI Build Week Challenge

This project was created for the **OpenAI Build Week Challenge**, exploring what can be built with GPT-5.6 and Codex. The stated submission deadline is **Tuesday, July 21, 2026 at 5:00 PM PT**.

GPT-5.6 and Codex have been used for planning, research, implementation, testing, and documentation under the maintainer's direction. This repository is an independent competition submission, not an official OpenAI product. More detail is in the [Build Week note](docs/BUILD_WEEK.md).

## Project ownership and contributions

This is an owner-maintained project. The maintainer controls scope, design, priorities, releases, and whether any issue or pull request is accepted. External contributions are not actively solicited, and there is no promise of review, support, response time, or roadmap influence. You are welcome to use or fork the project under the MIT License.

Security reports are different: please follow [SECURITY.md](SECURITY.md) and do not publish exploitable details in a normal issue.

## License and disclaimer

Licensed under the [MIT License](LICENSE). The software is provided **as is**, without warranty. The license contains an express limitation of liability. This repository's warnings and documentation do not create a support contract or additional warranty.
