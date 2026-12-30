# Benchmarking

Database Accelerator includes a bounded comparison runner. It measures one configured MySQL/MariaDB server through two paths:

1. Direct database connections.
2. Logical clients sharing the accelerator's bounded upstream pool.

It is evidence for connection efficiency. It is not a universal speed claim.

## Safety boundary

The runner:

- Requires an enabled upstream and credentials with `CREATE DATABASE` and `DROP DATABASE` privileges.
- Creates one random database named `dba_benchmark_<8 hex characters>`.
- Creates and fills one InnoDB table inside it.
- Runs bounded primary-key point reads with no accelerator cache.
- Removes the isolated database before returning, including most failure paths.
- Rejects more than 256 clients, 32 active workers, 100,000 operations, or 10,000 rows.

Do not run it on a production server during traffic. Database benchmarks consume connections, CPU, memory, and I/O.

## Run

```text
accelerator benchmark --config accelerator.yaml \
  --clients 64 \
  --concurrency 8 \
  --operations 3000 \
  --rows 5000
```

The default output is `<data_dir>/benchmark-latest.json`. The Setup page of the console shows the latest report.

Every report records the server identity and relevant settings, accelerator build, driver version, operating system, CPU profile, workload seed, dataset digest, storage engine, network path, heap-allocation peak, and goroutine peak. `server_config_digest` and `dataset_digest` make accidental run drift visible.

## Read the result

- `connection_reduction_percent`, `connections_saved`, and `fan_in_ratio` are the primary product evidence.
- `client_ready_speedup` measures how long all logical clients took to become ready.
- `throughput_change_percent` and `p95_latency_change_percent` may be negative. Negative values are retained and shown.
- The scope statement binds the result to one machine, server, binary, and workload.

Very short local reads can fall below the operating system timer resolution. The UI displays a recorded zero latency as `<0.001 ms`; it does not invent extra precision.

## Developer benchmarks

`BenchmarkIntegrationQuery` and `BenchmarkIntegrationRequest` in `internal/gateway` compare a direct connection with the gateway, for one statement and for a whole short web request (connect, session settings, one query, leave). They use the same variables as the integration tests:

```text
go test ./internal/gateway -run '^$' -bench BenchmarkIntegration
```

Measured on 2026-12-30 with MariaDB 11.7.2 on the same Windows machine, `SELECT 1`:

| | Direct | Through the gateway |
|---|---|---|
| One client, per statement | 50 µs | 108 µs |
| 20 parallel clients, per statement | 7.2 µs | 14.7 µs |
| Whole short web request: connect, settings, one query, leave | 1.27 ms | 1.20 ms |

Two thirds of the gateway's time are socket calls for the extra hop. The share shrinks as statements take longer.

## Applications

Measured on 2026-12-30 with Docker Desktop on the same Windows machine. Two identical web containers used one database, one directly and one through the accelerator. Ten percent of the requests were writes, and every confirmed write was found in the database afterwards.

| 20 visitors at once | Direct | Through the accelerator |
|---|---|---|
| WordPress, pages per second | 51 to 53 | 53 to 57 |
| WordPress, connections opened in 23 seconds | about 1,270 | about 30 |
| BookStack (Laravel), pages per second | 134 to 163 | 123 to 140 |
| BookStack, median page time under light load | 32 to 36 ms | 40 to 41 ms |

BookStack sends about 90 commands to the database for each page, because Laravel prepares every statement. Each one takes the extra hop, so its pages are slower by 5 to 9 ms.

| 80 visitors at once, database limited to 30 connections | Direct | Through the accelerator |
|---|---|---|
| WordPress | 98% of requests failed, 38 good pages per second | none failed, 54 pages per second |
| BookStack | 96% of requests failed, 14 good pages per second | none failed, 102 pages per second |

Failed requests return quickly and were repeated at once, which raises their share.

| The database restarts while both sites get 10 requests per second | Direct | Through the accelerator |
|---|---|---|
| WordPress, MySQL, normal restart | 44 failed | 0 failed, longest answer 6.0 s |
| BookStack, MariaDB, normal restart | 10 failed | 0 failed, longest answer 4.5 s |
| BookStack, MariaDB, killed and started after 3 s | 65 failed | 0 failed, longest answer 8.4 s |

## Recorded runs of the first version

These reports were made with an earlier version, which sent about 20 statements to the database for each one of a client. The current version sends one. They are kept for history.

The repository includes two reproducibility runs from each first supported server family:

- MariaDB 11.7.2 on Windows amd64: [run A](benchmarks/2026-07-19-mariadb-11.7.2-windows-amd64-run-a.json) and [run B](benchmarks/2026-07-19-mariadb-11.7.2-windows-amd64-run-b.json).
- Oracle MySQL 8.4.10 in a Linux x86-64 container on the same Windows host: [run A](benchmarks/2026-07-19-mysql-8.4.10-linux-container-windows-host-run-a.json) and [run B](benchmarks/2026-07-19-mysql-8.4.10-linux-container-windows-host-run-b.json).

The earlier [competition report](benchmarks/2026-07-19-mariadb-11.7.2-windows-amd64.json) remains available for history.

- 64 logical clients.
- 8 active workers.
- 3,000 point reads per path; direct path measured twice.
- 64 direct database connections versus 8 through the accelerator.
- 87.5% fewer physical connections and 8.0x fan-in.
- Zero errors across 9,000 measured operations.
- Each server pair recorded the same server-config and dataset digests.
- MariaDB pair variance was 29.42% direct and 6.79% accelerated; MySQL pair variance was 17.87% direct and 10.61% accelerated. These noisy short-run throughput values are not product claims.
- Direct reads were faster in all four local microbenchmarks. The reports retain the regression instead of filtering it.
- Cleanup verification found zero `dba_benchmark_%` schemas on both servers after all runs.

That result supports connection consolidation. It does not support a query-throughput claim.
