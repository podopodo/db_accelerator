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

## Comparison in Docker

Measured on 2026-12-31 with Docker Desktop on one Windows machine with 20 threads. The scripts are in [bench/compare](../bench/compare/README.md), and all numbers are in [2026-12-31-docker.json](benchmarks/2026-12-31-docker.json). For the tests at the connection limit, the accelerator was stopped while the direct side was measured, so that its idle connections took no slots.

### Latency

MySQL 8.4 with sysbench. The database could use 6 processors, the accelerator 4. Median (95% of all) in milliseconds:

| | Direct | Through the accelerator | Added to the median |
|---|---|---|---|
| One read by its key | 0.04 (0.07) | 0.13 (0.18) | 0.09 |
| Transaction with 18 statements | 2.8 (3.4) | 4.6 (5.5) | 1.8 |
| Short request: connect, one read, one write in a transaction, leave | 2.1 (2.6) | 2.5 (3.5) | 0.4 |
| One read, 16 clients without a pause | 0.06 (0.13) | 0.34 (0.81) | 0.27 |
| Transaction with 18 statements, 16 clients without a pause | 6.3 (10.1) | 11.2 (22.7) | 4.9 |

Every message to the database takes about 0.09 ms longer. A page with 20 statements is about 2 ms slower. The accelerator also needs processor time: with 4 processors it passed on about 30,000 small reads per second, while 16 direct clients read 136,000. Do not put it in front of a few clients that keep the database busy without a pause.

### Traffic without errors

MySQL 8.4 with its usual limit of 151 connections. The accelerator used at most 50 of them.

| | Direct | Through the accelerator |
|---|---|---|
| Clients connected at once, 200 transactions per second in total | 150 worked, 200 were refused | 5,000 worked (the most tested), with the same response time as 100 |

In the next test, every request connects, reads ten rows, writes one in a transaction, does other work as PHP does, and leaves. The numbers are failed requests in 10 seconds.

| Requests per second | Direct, 100 ms per request | Accelerator, 100 ms | Direct, 300 ms per request | Accelerator, 300 ms |
|---|---|---|---|---|
| 200 | | | 0 | 0 |
| 300 | | | 2 | 0 |
| 500 | 0 | 0 | 607 (12%) | 0 |
| 1,000 | 111 (1%) | 0 | 3,907 (40%) | 0 |
| 1,500 | 1,577 (10%) | 0 | | |
| 2,000 | 5,682 (28%) | 0 | 12,188 (60%) | 0 |
| 3,000 | 13,668 (46%) | 0, but 1.5 s per request | 21,323 (71%) | 0, but 0.7 s per request |

- Directly, the limit is 151 connections divided by the time a request keeps its connection. Slower requests lower it.
- Through the accelerator, that time does not matter, because a client that does something else holds no connection. The limit was about 2,650 to 2,900 requests per second, where the accelerator used all of its 4 processors. Above that, requests wait instead of failing.
- 140 instead of 50 database connections changed that limit little.

So the same database served at least 2 times as many requests without an error when each took 100 ms, and about 7 times as many when each took 300 ms.

### TPC-C

go-tpc with 4 warehouses and 32 clients that never pause, two runs each: 21,000 and 22,200 orders per minute directly, 18,000 and 19,000 through the accelerator, which is about 15% fewer. The consistency checks passed after every run.

### WordPress and BookStack

Each application ran twice on one database: directly and through the accelerator. One request in ten saved something, and every confirmed one was found in the database.

| Page time, median (95% of all) | Direct | Through the accelerator |
|---|---|---|
| WordPress, MySQL 8.4 | 33 (44) ms | 36 (48) ms |
| BookStack (Laravel), MariaDB 11.8 | 28 (39) ms | 32 (48) ms |

| The database restarts, 10 pages per second for 25 seconds | Direct | Through the accelerator |
|---|---|---|
| WordPress | 42 of 251 failed | 0 failed, longest answer 2.5 s |
| BookStack | 11 of 251 failed | 0 failed, longest answer 1.3 s |

Visitors who pause about 2 seconds between pages, with a database limited to 30 connections, of which the accelerator used at most 20. Failed requests and the median page time:

| Visitors | WordPress, direct | WordPress, accelerator | BookStack, direct | BookStack, accelerator |
|---|---|---|---|---|
| Up to 200 | 0, 33 ms | 0, 38 ms | 0, 27 ms | 0, 38 ms |
| 400 | 602 of 2,053 | 0, 1.4 s | 836 of 2,144 | 0, 1.3 s |
| 600 | not tested | not tested | 2,331 of 3,146 | 0, 3.2 s |

The 30 connections were enough for 200 visitors, and up to there the accelerator only adds a few milliseconds. At 400, the 6 processors of the web server were the limit. Pages pile up then. Directly, that uses up the connections and pages fail. Through the accelerator they are slow, but they arrive. It does not make PHP faster.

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
