# Comparison in Docker

Compares the same work directly on the database and through the accelerator. Only existing software is used: WordPress, BookStack (Laravel), sysbench, go-tpc and k6. The programs written for it are a model of a PHP request (`request.lua`), one of a query with parameters (`prepared.lua`), and a check of transactions (`ledger`).

You need Docker with about 12 GB of memory, Python 3 and 40 minutes. Nothing is published on your network. All names start with `dba-bench-`, and the passwords are only for these containers.

```text
python bench/compare/compare.py all --out docs/benchmarks/my-run.json
python bench/compare/compare.py clean
```

Run one test alone by its name, for example `compare.py requests`. Do not use the computer for other work meanwhile. The website tests install their application anew each time, because pages get longer with what visitors have saved.

| Test | Question |
|---|---|
| `latency` | How much longer does one read, one transaction or one short request take? |
| `connections` | How many clients can stay connected? |
| `requests` | How many web requests per second work without an error, with a database that allows 151 connections? |
| `slow_requests` | The same with requests that hold their connection for 300 instead of 100 ms. |
| `transactions` | Does the database agree with what 100 clients were told, after killed connections and crashed servers? |
| `tpcc` | Do the consistency checks of TPC-C pass, and how many orders are processed? |
| `wordpress`, `bookstack` | How long do pages take, what does a database restart do, and how many visitors at once work with 30 database connections? |

The latest results and what they mean are in [docs/BENCHMARKING.md](../../docs/BENCHMARKING.md).
