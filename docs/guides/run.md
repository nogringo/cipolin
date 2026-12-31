---
label: Run Cipolin
order: 201
icon: play
---

# Run Cipolin

This guide covers local and Docker setup.

## Prerequisites

- Go 1.22+ (for local build)
- Docker + Docker Compose (for containerized run)
- Neo4j with Graph Data Science plugin enabled

## 1) Configure Environment

Create `.env` from the example:

```bash
cp .env.example .env
```

Important variables:

```env
NIP85_MASTER_KEY=<hex-private-key>
PORT=3334
RELAY_URL=wss://cipolin.example.com
STORAGE_RELAYS=wss://my-storage-0.relay.example,wss://my-storage-1.relay.example #storage relays store the final computed assertion events
FALLBACK_RELAYS=wss://relay.ditto.pub,wss://relay.primal.net,wss://nostr.wine,wss://relay.damus.io
DB_PATH=./data/cipolin.db
FETCH_TTL_SECONDS=60
FETCH_TIMEOUT_SECONDS=30

NEO4J_URI=neo4j://localhost:7687
NEO4J_USERNAME=neo4j
NEO4J_PASSWORD=your_password
NEO4J_DATABASE=neo4j
RANK_CACHE_TTL_SECONDS=15
NEO4J_QUERY_TIMEOUT_SECONDS=20

ENABLE_NIP42_AUTH=false
REQUEST_POLICY_PLUGIN=
REQUEST_POLICY_TIMEOUT_MS=1500
REQUEST_POLICY_FAIL_OPEN=false
```

Notes:

- `NEO4J_PASSWORD` is required. Cipolin exits if it is missing.
- Generate your own `NIP85_MASTER_KEY` with `openssl rand -hex 32` and keep it secret. If it is empty, Cipolin generates a temporary key on every boot, so the metric public keys change each time.
- Earlier versions of `.env.example` contained a real key. It is public, so Cipolin refuses to start with it. Replacing it changes your metric public keys: users who list the old ones in their kind 10040 event must update it.
- `RELAY_URL` is the public URL of the relay. NIP-42 AUTH events must name it, so set it to the URL that clients connect to. If it is empty, AUTH events must name the URL of the request.
- `FALLBACK_RELAYS` is used when the storage relays have no popular relay list or no NIP-65 list for a user. If it is empty, Cipolin uses the list above.

Optional request policy plugin example:

```bash
chmod +x ./scripts/request-policy.js
REQUEST_POLICY_PLUGIN=./scripts/request-policy.js \
ALLOW_PUBKEYS=<hex-pubkey> \
RATE_LIMIT_PER_MIN=60 \
go run ./cmd/cipolin/main.go
```

## 2) Start Neo4j (with GDS)

From the repository root:

```bash
docker compose -f neo4j/docker-compose.yaml up -d
```

This publishes:

- Neo4j Browser: `http://localhost:7474`
- Bolt: `neo4j://localhost:7687`

Default credentials from compose example:

- user: `neo4j`
- password: `your_password`

## 3) Run Locally (Go)

```bash
go run ./cmd/cipolin/main.go
```





## Operational Notes

- Local event cache is persisted in BoltDB (`DB_PATH`).
- Finalized assertion events are published to `STORAGE_RELAYS`.
- User rank relies on Neo4j GDS PageRank over ingested follow edges.
