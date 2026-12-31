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

The comparison below is the better guide to what an application notices.

## Comparison in Docker

Measured on 2026-12-31 with Docker Desktop on one Windows laptop with 20 threads. The scripts are in [bench/compare](../bench/compare/README.md), and all numbers are in [2026-12-31-docker-3dfdc9c.json](benchmarks/2026-12-31-docker-3dfdc9c.json). For the tests at the connection limit, the accelerator was stopped while the direct side was measured, so that its idle connections took no slots.

A laptop is not a quiet place for this. Its disk paused for 10 to 30 ms now and then, and it became slower when it was hot. Both sides had the same conditions, but differences of a few milliseconds between two pages mean nothing.

### Latency

MySQL 8.4 with sysbench, median of 5 turns. The database could use 6 processors, the accelerator 4. Median (95% of all) in milliseconds:

| | Direct | Through the accelerator | Added to the median |
|---|---|---|---|
| One read by its key | 0.04 (0.08) | 0.07 (0.13) | 0.03 |
| Prepare, read by key, close | 0.10 (0.20) | 0.11 (0.19) | 0.01 |
| Transaction with 18 statements | 3.1 (4.0) | 4.3 (5.5) | 1.2 |
| Short request: connect, one read, one write in a transaction, leave | 2.4 (3.1) | 2.5 (3.5) | 0.1 |
| One read, 16 clients without a pause | 0.08 (0.17) | 0.26 (0.43) | 0.18 |
| Prepare, read by key, close, 16 clients without a pause | 0.21 (0.39) | 0.42 (0.72) | 0.21 |
| Transaction with 18 statements, 16 clients without a pause | 8.0 (11.9) | 11.2 (15.0) | 3.3 |
| Short request, 16 clients without a pause | 5.9 (7.6) | 6.1 (7.8) | 0.2 |

A statement takes 0.03 to 0.07 ms longer when the accelerator is not busy. It answers some of them itself, such as a repeated `PREPARE` or `SET`, and that makes up for a part.

The accelerator also needs processor time: with 4 processors it passed on about 58,000 small reads per second, while 16 direct clients read 114,000. Do not put it in front of a few clients that keep the database busy without a pause.

An [earlier version](benchmarks/2026-12-31-docker.json) from the same day needed 0.13 (0.18) ms for one read, 4.6 (5.5) for the transaction, and 0.34 (0.81) for one read with 16 clients, at 30,000 reads per second.

### Traffic without errors

MySQL 8.4 with its usual limit of 151 connections. The accelerator used at most 50 of them.

| | Direct | Through the accelerator |
|---|---|---|
| Clients connected at once, 200 transactions per second in total | 150 worked, 200 were refused | 5,000 worked (the most tested), with the same response time as 100 |

In the next test, every request connects, reads ten rows, writes one in a transaction, does other work as PHP does, and leaves. The numbers are failed requests in 10 seconds.

| Requests per second | Direct, 100 ms per request | Accelerator, 100 ms | Direct, 300 ms per request | Accelerator, 300 ms |
|---|---|---|---|---|
| 200 | | | 0 | 0 |
| 300 | | | 23 (1%) | 0 |
| 500 | 0 | 0 | 265 (5%) | 0 |
| 1,000 | 16 (0.2%) | 0 | 4,126 (41%) | 0 |
| 1,500 | 2,311 (15%) | 0 | | |
| 2,000 | 5,951 (30%) | 0 | 12,914 (65%) | 0 |
| 3,000 | 14,504 (48%) | 0 | 21,225 (70%) | 0 |
| 4,000 | 23,028 (57%) | 0, but 1.3 s per request | | |

- Directly, the limit is 151 connections divided by the time a request keeps its connection: at best 1,510 requests per second at 100 ms and 503 at 300 ms. Slower requests lower it.
- Through the accelerator, that time does not matter, because a client that does something else holds no connection. The limit was about 3,300 requests per second. Above that, requests wait instead of failing.
- 140 instead of 50 database connections did not change that limit.

So the same database served about 2 times as many requests without an error as 151 connections allow when each took 100 ms, and 6 times as many when each took 300 ms. The 3,000 per second in that test were not yet the limit.

### TPC-C

go-tpc with 4 warehouses and 32 clients that never pause, two runs each: 21,800 and 18,400 orders per minute directly, 18,100 and 20,900 through the accelerator. That is about 3% fewer on average, and less than the difference between two equal runs. The consistency checks passed after every run.

### WordPress and BookStack

Each application ran twice on one database: directly and through the accelerator. One request in ten saved something, and every confirmed one was found in the database.

| Page time, median (95% of all) | Direct | Through the accelerator |
|---|---|---|
| WordPress, MySQL 8.4 | 34 (46) ms | 36 (47) ms |
| BookStack (Laravel), MariaDB 11.8 | 34 (46) ms | 31 (44) ms |

| The database restarts, 10 pages per second for 25 seconds | Direct | Through the accelerator |
|---|---|---|
| WordPress | 40 of 251 failed | 0 failed, longest answer 4.6 s |
| BookStack | 11 of 251 failed | 0 failed, longest answer 1.3 s |

The longest answer is about one second longer than the restart of the container, which took 1 to 4 seconds with MySQL.

Visitors who pause about 2 seconds between pages, with a database limited to 30 connections, of which the accelerator used at most 20. Failed requests and the median page time:

| Visitors | WordPress, direct | WordPress, accelerator | BookStack, direct | BookStack, accelerator |
|---|---|---|---|---|
| 50 | 0, 33 ms | 0, 36 ms | 0, 30 ms | 0, 33 ms |
| 100 | 0, 37 ms | 0, 40 ms | 0, 31 ms | 0, 45 ms |
| 200 | 0, 49 ms | 0, 99 ms | 0, 43 ms | 0, 49 ms |
| 400 | 847 of 1,813 | 0, 1.9 s | 833 of 2,148 | 0, 1.0 s |
| 600 | not tested | not tested | 2,268 of 3,137 | 0, 2.4 s |

The 30 connections were enough for 200 visitors, and up to there the accelerator only adds time. How much depends on how close the computer is to its limit: an hour earlier, 200 visitors of WordPress waited 35 ms directly and 39 ms through the accelerator. At 400, the 6 processors of the web server were the limit. Pages pile up then. Directly, that uses up the connections and pages fail. Through the accelerator they are slow, but they arrive. It does not make PHP faster.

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
