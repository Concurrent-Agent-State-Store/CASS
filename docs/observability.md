# Observability: Prometheus and Grafana

`docker compose up -d` starts Prometheus and Grafana with the dashboard preloaded. Prometheus scrapes every storage node's `GET /metrics` and the workload generator's agent metrics on port 9100. Metric names are frozen in `docs/api.md` section 4; every query in the dashboard uses only those names.

| Service | URL | What it is |
|---|---|---|
| Grafana | http://localhost:3000 | Opens on the **CASS overview** dashboard |
| Prometheus | http://localhost:9090 | Raw queries; `/targets` shows which scrapes are up |

## Run it locally

```bash
docker compose up -d                                     # Prometheus + Grafana
go run ./cmd/mockserver --strategy occ --port 8080       # or a real storage node
# run a workload against it, then open http://localhost:3000
```

Grafana lets anyone view dashboards without logging in. To edit, sign in as `admin` (password below).

Scrape interval is 5 s and the dashboard refreshes every 5 s. Rates use `$__rate_interval`, which is 20 s here, so a panel lags a new run by up to 20 s and its lines decay over 20 s after the run ends.

### Ports and credentials

| Variable | Default | Effect |
|---|---|---|
| `GRAFANA_ADMIN_PASSWORD` | `admin` | Password of the Grafana `admin` user |
| `OBS_BIND_ADDR` | `127.0.0.1` | Host address the two ports bind to |

Set them in the shell or in a `.env` file next to `docker-compose.yml` (`.env` is gitignored; never commit it).

- The default bind address `127.0.0.1` keeps both UIs reachable from your own machine only. Prometheus has no authentication at all, so do not widen this without a firewall in front of it.
- `GRAFANA_ADMIN_PASSWORD` only takes effect when the `grafana-data` volume is first created. To change it later, use the Grafana UI, or run `docker compose down -v` (this also deletes stored metrics).
- Pinned images: `prom/prometheus:v3.16.0`, `grafana/grafana:12.4.16`. Bump them deliberately and re-check the dashboard.

### Scrape targets

`deploy/prometheus/prometheus.yml` has two jobs:

| Job | Target now | Change when |
|---|---|---|
| `cass-storage` | `host.docker.internal:8080` (the mock server on your host) | Issue #3 puts storage nodes in this compose file: use their service names, for example `node1:8080` |
| `cass-agent` | `host.docker.internal:9100` (workload generator, issue #5) | Rarely. It shows as down until the generator runs |

After editing, run `docker compose restart prometheus`. Compose services share one network, so service names resolve with no extra setup. On Docker Desktop `host.docker.internal` resolves by itself. On Linux the compose file maps it to the host gateway (this needs Docker Engine 20.10 or newer, and has not been tested on Linux in this repo), and the process on the host must listen on all interfaces, not only `127.0.0.1`.

## Dashboard panels

| Panel | Metric | Has data when |
|---|---|---|
| Requests per second by op and result | `cass_requests_total` | Any node is serving |
| Request latency p50 / p99 by strategy | `cass_request_duration_seconds` | Any node is serving |
| Commits vs conflicts | `cass_commits_total` | Commits happen. `conflict` appears only under `occ` |
| Leases per second by result | `cass_leases_total` | Strategy is `locking` |
| WAL fsync latency p50 / p99 by node | `cass_wal_fsync_duration_seconds` | Storage nodes with a WAL (issue #4). The mock has none, so this panel stays empty on it |
| Wasted reasoning seconds per second, by reason | `cass_agent_wasted_seconds_total` | The workload generator runs (issue #5) |
| Wait seconds per second | `cass_agent_wait_seconds_total` | Same |
| Abandoned transactions per second | `cass_agent_txns_total{outcome="abandoned"}` | Same, and a transaction gives up |
| Unavailable seconds per second | `cass_agent_unavailable_seconds_total` | Same, and a node is unreachable |
| Transaction duration p50 / p99 by strategy | `cass_agent_txn_duration_seconds` | Same |

The mock server uses the default Prometheus histogram buckets (smallest 5 ms), so its latency curves move in coarse steps. The queries work with any bucket layout.

![Dashboard during an OCC run with conflicts against the mock server](grafana-occ-conflicts.png)

The screenshot shows the dashboard during an OCC run against the mock server: about 200 commits and 175 conflicts per second. The lease, WAL and agent panels show no data because that run had no leases, no WAL and no workload generator.

## Change the dashboard

The file `deploy/grafana/dashboards/cass.json` is the source of truth. Grafana re-reads it every 10 s.

1. Edit in the Grafana UI (sign in as `admin`).
2. Export > Export as JSON, and leave the option to export for use in another instance **off** (turning it on replaces the datasource uid, and the dashboard stops matching the provisioned datasource).
3. Overwrite `deploy/grafana/dashboards/cass.json` and commit it. UI edits that are not exported are lost when the volume is reset.

The datasource uid `cass-prometheus` (`deploy/grafana/provisioning/datasources/prometheus.yml`) must match every `datasource.uid` in the dashboard JSON.

## Run it on EC2

The same compose file runs on an EC2 instance. It has not been run on EC2 yet (the stack was tested on Docker Desktop for Mac), so check `/targets` after the first start.

1. Install Docker with the Compose plugin, clone the repo, and create `.env` next to `docker-compose.yml` before the first `docker compose up` (Grafana reads the password only when it creates its volume):
   ```
   GRAFANA_ADMIN_PASSWORD=<a password only the team knows>
   OBS_BIND_ADDR=0.0.0.0
   ```
2. Security group of the monitoring instance, inbound: TCP 3000 and TCP 9090, each only from the team members' IPs (`/32`). Never `0.0.0.0/0`: anonymous viewing is on and Prometheus has no login, so the security group is the only access control.
   Alternative with nothing open: leave `OBS_BIND_ADDR` at its default and tunnel, `ssh -L 3000:localhost:3000 -L 9090:localhost:9090 <ec2-host>`.
3. Point Prometheus at the real targets in `deploy/prometheus/prometheus.yml`:
   - Storage nodes in this compose file: service names, no change from the local setup.
   - Storage nodes as plain processes on the same instance: keep `host.docker.internal:<port>`. The node must listen on all interfaces, not only `127.0.0.1`.
   - Nodes or the workload generator on other instances: their private IPs, for example `10.0.1.12:8080` and `10.0.1.20:9100`. On those instances, allow TCP 8080 and 9100 only from the monitoring instance's security group.
4. `docker compose up -d`, then open Prometheus `/targets` and confirm every target is up before starting a run.
5. Confirm the default password is gone: `curl -s -o /dev/null -w '%{http_code}\n' -u admin:admin http://localhost:3000/api/user` must print `401`. If it prints `200`, the volume was created without `.env`; run `docker compose down -v` and start again.

### Alternative: CloudWatch agent

If you would rather not run Prometheus, a recent CloudWatch agent (version 1.300070.0 or later, according to the AWS documentation) can scrape the same `/metrics` endpoints and send them to CloudWatch, where Query Studio runs PromQL, including `histogram_quantile`. You give the agent a standard Prometheus scrape config (a file shaped like `deploy/prometheus/prometheus.yml`, with real addresses instead of `host.docker.internal`) through `opentelemetry.collect.prometheus.config_path` in the agent configuration. See [Scrape Prometheus metrics on Amazon EC2 instances](https://docs.aws.amazon.com/AmazonCloudWatch/latest/monitoring/CloudWatch-Agent-PrometheusEC2.html). This path is not set up or tested in this repo: whether the metric and label names arrive unchanged, and whether the dashboard queries run as written, is unverified. The compose stack above is the supported one.

## Stop and reset

```bash
docker compose down        # stop, keep stored metrics and Grafana state
docker compose down -v     # stop and delete both volumes
```
