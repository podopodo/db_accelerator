# Deployment

Database Accelerator is a beta. Test it with a copy of your application first, and keep the direct connection settings so you can go back.

Run it on the application's machine or next to it. Every statement passes through, so the way to it should be short.

## Choose the limits

| Setting | Advice |
|---|---|
| `limits.max_upstream_connections` | The most statements that run at the same time. Start with 4 times the database's CPU cores. It must stay below the server's `max_connections` (151 by default) minus what other programs use. Unused connections stay open for a minute and count too. |
| `limits.max_logical_connections` | At least the number of workers of your application that can be connected at once. |
| `limits.queue_timeout` | How long a statement waits for a free connection before the client gets error 1040. New statements also wait up to 80% of this time for a database that restarts. |
| `limits.statement_timeout` | Off by default. Cancels statements that run longer. |
| `limits.client_idle_timeout` | Closes clients that have been idle for longer, like the server's `wait_timeout`. |

Give the accelerator processors: with 4 it passed on about 30,000 small statements per second. It needs little memory, 66 MiB with 3,000 clients.

More connections do not make a database faster. When the console shows waiting statements, first look for slow statements and long transactions.

## Keep it fast

- **Place.** The way between the application, the accelerator and the database counts for every statement. Avoid a load balancer or another proxy in between.
- **Processors.** The accelerator uses only as many as the load needs, within the CPU limit of its container. Do not set `GOMAXPROCS`, unless you want a fixed number.
- **`server.low_latency`** is on by default and works on Linux. While processors are idle, connections look for the answer of a small statement for up to 0.2 ms instead of going to sleep. While only one client is active, its connection also looks for the next statement for up to 1 ms. This takes processor time, at most half of the accelerator's processors, and stops when they are needed for other work. An accelerator without traffic uses less than 1% of one processor. Set it to `false` if you pay for processor time.
- **Encryption to the database** costs about 0.015 ms for each statement. On a network that only you use, `upstream.tls_mode: disabled` saves it.

## The database account

All clients of a pooled accelerator act as the account in `upstream.user`. Give it only what the application needs. Do not use `root`, and do not grant `SUPER`, `FILE` or `PROCESS`.

`KILL QUERY` for its own connections needs no extra privilege.

## Docker Compose

Create local secret files:

```text
.secrets/admin_token
.secrets/client_password
.secrets/upstream_password
```

The admin token must contain at least 16 characters. The client password must contain at least 12 characters and must differ from the database password. Files under `.secrets/` are ignored by Git.

Set the other values in your shell or a local `.env` file, then start:

```text
DBA_UPSTREAM_HOST=host.docker.internal
DBA_UPSTREAM_PORT=3306
DBA_UPSTREAM_USER=accelerator
DBA_UPSTREAM_DATABASE=app
DBA_MYSQL_CLIENT_USER=accelerator
docker compose up --build -d
```

Both ports are published on the host's loopback address only:

- MySQL protocol: `127.0.0.1:13307`
- Console: `http://127.0.0.1:19090/`

Change the ports with `DBA_MYSQL_PORT` and `DBA_ADMIN_PORT`. `DBA_BIND_ADDRESS` publishes them on another address; read the next section first. Containers in the same Compose network reach the accelerator as `accelerator:3307` without a published port.

For an intentional passwordless local MariaDB account, leave `.secrets/upstream_password` empty and set `DBA_UPSTREAM_ALLOW_EMPTY_PASSWORD=true`. Never do that outside isolated development.

The container runs as UID 10001 with a read-only file system, without Linux capabilities, and with `no-new-privileges`.

## Networks and encryption

- **Clients to the accelerator.** Set `server.mysql_tls_mode: required` with `mysql_tls_cert_file` and `mysql_tls_key_file`. New connections use a replaced certificate without a restart. Without TLS the listener must stay on loopback, unless `mysql_allow_insecure_network: true` says that the network is protected in another way.
- **Accelerator to the database.** `upstream.tls_mode` works like the MySQL client's `--ssl-mode`. Use `verify-full` across networks; `preferred` does not protect against an attacker in between.
- **Console.** It speaks plain HTTP. Reach it through an SSH tunnel or a reverse proxy with HTTPS. Do not expose it to the internet.

## Watch it

`/metrics` serves Prometheus metrics and takes the admin token as a bearer token. The Setup page has the scrape configuration. Useful alerts:

| Alert | Condition |
|---|---|
| Database unreachable | `dba_database_up == 0` for 1 minute |
| Statements refused | `increase(dba_refusals_total{reason=~"queue_.*"}[5m]) > 0` |
| Pool exhausted | `dba_waiting_statements > 0` for 5 minutes |

`/readyz` says whether the process serves clients. It does not depend on the database, because restarting the accelerator would not bring the database back.

## Update and stop

On `SIGTERM` the accelerator accepts no new clients, disconnects idle ones, and lets open transactions finish for up to `server.shutdown_timeout`. Give the service manager a longer stop timeout than that. Applications reconnect as they would after a database restart.

## Build the image directly

```text
docker build \
  --build-arg VERSION=<tag> \
  --build-arg COMMIT=<git-sha> \
  --build-arg BUILD_DATE=<rfc3339-time> \
  -t database-accelerator .
```
