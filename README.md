# Web proxy in Go (Lab 2: Web proxy, realizarea transparenței în distribuire)

**Cloud lab (AWS: EC2, ECS Fargate, ElastiCache, CI/CD, Terraform):** see
[docs/CLOUD.md](docs/CLOUD.md). Run everything in containers locally with
`docker compose up --build`.

```
internal/model/      Employee, EmployeePatch, EmployeeList, Changes (JSON + XML tags)
internal/httpx/      content negotiation (Accept), body decoding (Content-Type), error replies
internal/dw/         the data-warehouse node
  store.go           Data: thread-safe map (sync.RWMutex)
  service.go         Service: validation and business rules
  controller.go      Controller: maps HTTP requests to service calls, + middleware
  sync.go            SyncService between DW nodes (push + pull, last-writer-wins)
internal/proxy/      the reverse proxy
  balancer.go        Round-Robin + health checks
  cache.go           response cache with TTL: in memory or Redis
  clients.go         client records (smart proxy): in memory or Redis
  proxy.go           forwarding, retries, cache policy and invalidation, /proxy/stats
cmd/dw               DW node            (Stage 1)
cmd/proxy            reverse proxy      (Stage 2)
cmd/source           data-source node: PUTs its employees, pulls changes back
cmd/client           client node: get / list / post / bench / raw / stats
data/                source-a.json (employees 1-5), source-b.xml (employees 6-10)
scripts/             start-demo.ps1 / stop-demo.ps1
```

```
 data sources ──PUT /employee/──────────┐
 (JSON, XML)  ──GET /update/employees/──┤          ┌─► DW :8081 ─┐
                                        ├─► PROXY ─┼─► DW :8082 ─┼─ sync (push + pull)
 clients ─────GET /employee/?id=1───────┤   :8080  └─► DW :8083 ─┘
              GET /employees/?offset=&limit=       round robin
              POST /employee/?id=1─────────┘   cache (memory / Redis)
```

## Running

Easiest (PowerShell, from this folder):

```powershell
.\scripts\start-demo.ps1
```

It builds everything into `bin\` and opens one window per component: three DW
nodes (8081-8083, each with 200 ms of artificial processing time), the proxy
(8080) and the two data sources. `.\scripts\stop-demo.ps1` stops them.

By hand, one terminal each:

```bash
go run ./cmd/dw -addr :8081 -peers http://localhost:8082,http://localhost:8083 -delay 200ms
```
```bash
go run ./cmd/dw -addr :8082 -peers http://localhost:8081,http://localhost:8083 -delay 200ms
```
```bash
go run ./cmd/dw -addr :8083 -peers http://localhost:8081,http://localhost:8082 -delay 200ms
```
```bash
go run ./cmd/proxy -backends http://localhost:8081,http://localhost:8082,http://localhost:8083
```
```bash
go run ./cmd/source -file data/source-a.json
```
```bash
go run ./cmd/source -file data/source-b.xml
```

Stage 1 alone (no proxy): start one DW node and point the tools at it with
`-target http://localhost:8081`.

Client commands (default target is the proxy):

```bash
go run ./cmd/client get -id 1                       # JSON
go run ./cmd/client get -id 1 -format xml           # XML
go run ./cmd/client list -offset 0 -limit 4
go run ./cmd/client post -id 3 -salary 4200 -position "Head of product"
go run ./cmd/client bench -n 300 -c 30 -path "/employees/?offset=0&limit=4"
go run ./cmd/client raw -method PUT -path /employee/ -type text/plain -body hello
go run ./cmd/client stats
```

In Git Bash, prefix commands whose argument starts with `/` with
`MSYS_NO_PATHCONV=1`, otherwise Git Bash turns `/update/employees/` into a
Windows path. PowerShell and cmd are not affected.

Tests: `go test ./...` (the Redis code is tested against an in-memory Redis,
miniredis, so no Redis server is needed).

### Redis (optional)

```powershell
docker run -d --name redis -p 6379:6379 redis:7
.\scripts\start-demo.ps1 -Redis
```

With `-redis localhost:6379` the proxy keeps its cache and its client records
in Redis. If Redis is not reachable the proxy refuses to start, rather than
silently falling back to memory.

## HTTP API (DW node, same paths through the proxy)

| Request | Who | Reply |
|---|---|---|
| `PUT /employee/` + body | data source | `201 Created` + `Location` for a new id, `200 OK` when replaced |
| `GET /employee/?id=1` | client | `200` + record and `Last-Modified`; `404` if unknown |
| `GET /employees/?offset=0&limit=4` | client | `200` + page (`total`, `offset`, `limit`, `items`), ordered by id |
| `POST /employee/?id=1` + partial body | client | `200` + modified record; only the fields sent change |
| `GET /update/employees/` + `If-Modified-Since` | data source, peer DW | `200` + records changed after that date, or `304 Not Modified`; `Last-Modified` is the next watermark |
| `PUT /internal/replicate` | peer DW only | `204`; the proxy answers `404` for `/internal/` |
| `GET /health` | proxy health check | `200` |
| `GET /proxy/stats`, `DELETE /proxy/cache` | proxy only | statistics; empty the cache |

Errors: `400` invalid data or query, `404` unknown id, `405` wrong method,
`406` the `Accept` header asks for something other than JSON/XML, `413` body
over 1 MiB, `415` body `Content-Type` is not JSON/XML, `502` (proxy) no node
could answer. Error bodies use the negotiated format (JSON for a 406).

## Design decisions

### Stage 1: the DW node

**Thread per request.** Go's `net/http` server starts a goroutine for every
connection and runs its requests on it, so requests from different clients
are processed in parallel. A goroutine is a lightweight thread scheduled by
the Go runtime. Start a node with `-delay 200ms` and run `client bench`: 30
concurrent requests finish in about 220 ms, not 30 × 200 ms, and the log shows
`in flight: N`.

**Thread-safe collection.** Go has no concurrent sorted map, so the store is a
`map[int]Employee` guarded by a `sync.RWMutex`: readers share the lock, a
writer holds it alone. A POST reads, changes and writes the record under one
lock, so two concurrent modifications cannot lose each other's change.
`TestConcurrentRequests` sends 50 parallel writers and checks nothing is lost.

**Controller → Service → Data.** The controller only deals with HTTP (query,
headers, status codes), the service with rules (validation, not found), the
store with data and locking. The service does not import `net/http`.

**XML or JSON, chosen by the client.** The client says what it wants in the
`Accept` header (standard HTTP content negotiation, with `q` weights). No
header means JSON. Anything else gets `406`. Bodies are read according to
`Content-Type`; others get `415`. Replies carry `Vary: Accept`, which tells any
cache that the same URL has different bodies depending on `Accept`. The same
Go struct has `json` and `xml` tags, so there is one model and two encodings.

**Validation.** Unknown JSON fields are rejected (catches typos), records need
a positive id and a name, salary cannot be negative, text is at most 100
characters, a POST must change at least one field and cannot change the id.

**Pull (If-Modified-Since).** A data source asks `GET /update/employees/` with
`If-Modified-Since` = the `Last-Modified` of its previous reply. The node
returns the records changed after that date, or `304 Not Modified` with an
empty body. HTTP dates have one-second precision, so the watermark is moved
back one second: a record may come twice (harmless, the source compares and
ignores unchanged ones) but is never missed. The source writes changes back
into its own file. The optional PUSH variant is not implemented for sources;
it is used between DW nodes (below).

### Stage 2: the proxy

**Reverse proxy and transparency.** Clients know only `localhost:8080`. They
do not know how many nodes exist, which one answered, or whether a node
answered at all (cache). `X-Served-By` and `X-Cache` are there only to make
this visible in the demo. Forwarding is written by hand (not
`httputil.ReverseProxy`): the proxy reads the request, removes hop-by-hop
headers (`Connection`, `Keep-Alive`, ...), adds `X-Forwarded-For`,
`X-Request-ID` and `Via`, sends it to the chosen node and copies the reply
back.

**Smart proxy.** It keeps the client's connection open while it waits for the
node, and between requests (HTTP keep-alive, `IdleTimeout` 2 min). It keeps a
pool of open connections to the nodes, so a request does not pay a new TCP
handshake. It tags every request with an `X-Request-ID` (correlation id, also
logged by the node). It keeps a record per client (`X-Client-ID`, or the IP):
request count, last node, last seen, in memory or in Redis. See
`client stats`.

**Load balancing: Round-Robin.** The healthy nodes take turns
(`counter mod number_of_healthy_nodes`). A health check (`GET /health` every
2 s) takes dead nodes out and puts them back when they answer. If a request
fails on a node, that node is marked down and the request goes to the next
one. GET and PUT are idempotent, so they are always retried. POST is not, so
it is retried only when the connection could not even be opened (the first
node certainly did not process it). If every node fails, the client gets
`502 Bad Gateway`.

**Caching.**
- Only plain `GET /employee/` and `GET /employees/` replies with status 200
  are stored. `/update/` (sync traffic, must be fresh) and conditional
  requests are never cached.
- The key is method + path + sorted query + the negotiated format, so an XML
  client never gets a cached JSON body, and `?limit=4&offset=0` and
  `?offset=0&limit=4` share one entry.
- Every entry expires after the TTL (`-ttl`, default 10 s), so a stale answer
  lives at most that long.
- A successful PUT or POST through the proxy empties the cache (invalidation),
  so reads after a write are fresh at once.
- Race: a GET may be in flight while a write purges the cache; its (old)
  answer is then not stored. A generation counter, bumped on every purge,
  detects this.
- The client can send `Cache-Control: no-cache` (skip the cached copy) or
  `no-store` (do not use the cache at all).
- Replies served from cache get `X-Cache: HIT` and `Age`. With nodes started
  with `-delay 200ms`, a miss took 221 ms and the next identical request, a
  hit, 18 ms.

### Several DW nodes: keeping the data equal

With a load balancer, a PUT can land on node A and the next GET on node B, so
every node must have every record. The lab recommends one shared Cassandra
database, which removes the problem: all nodes read and write the same store.
Without Cassandra, this project does what the lab's diagram calls
SyncService, using HTTP between nodes:

- **Push.** After a local write a node sends the new version to every peer
  (`PUT /internal/replicate`) in parallel and waits for them before replying.
  When the client gets its answer, all running nodes have the change.
- **Pull.** At startup, before accepting requests, and then every 5 s, a node
  asks every peer `GET /update/employees/` with `If-Modified-Since`, the same
  endpoint the sources use. A node that was down catches up, and a push that
  failed is repaired.
- **Conflicts: last writer wins.** Every write stamps `updatedAt` (always
  increasing per record). A node keeps the version with the newest
  `updatedAt`.

Demo: stop one node, modify a record, start the node again. Its log shows
`pulled 10 change(s)` before `listening`, and it serves the new value.

## Known limitations

- Data lives in memory: if every node stops at once it is gone, until the
  sources PUT it again on their next start. A shared database (Cassandra) or a
  file per node would fix this.
- Last-writer-wins trusts the clocks. All nodes run on one machine here; on
  several machines clock skew could pick the wrong winner (version vectors or
  a single database fix this).
- The cache is invalidated only by writes that go through the proxy. A write
  sent straight to a node shows up in the proxy after at most the TTL.
- Cache stampede: when an entry is missing, N simultaneous identical requests
  all go to the nodes (the first `bench` round shows 30 misses). Coalescing
  identical in-flight requests (singleflight) would send only one.
- The whole cache is purged on any write, which is simple and always correct
  but throws away entries the write did not affect.
