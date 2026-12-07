# musql cloud

musql cloud hosts musql databases on your own machines, on one node or as a
cluster. Each database gets a libSQL (Hrana) endpoint that `@libsql/client` and
the other libSQL clients connect to. The server also has a web console, sign-in,
branching, point-in-time restore, and export to the C SQLite file format. The
`musql` CLI manages it from a terminal.

This page covers running it. [DESIGN.md](DESIGN.md) covers how it works.

## Run it

### Docker

```sh
docker run --rm -it -v musql-cloud:/data ghcr.io/samyfodil/musql-cloud init --admin-email you@example.com
docker run -d --name musql-cloud -p 8080:8080 -v musql-cloud:/data ghcr.io/samyfodil/musql-cloud
```

`init` creates the admin account and asks for its password twice. Without a
terminal, it reads one line from stdin instead: `echo "$PASSWORD" | docker run --rm -i …`.
Running it again resets a lost password. Then open http://localhost:8080 and
sign in.

The image is built for linux/amd64 and linux/arm64, tagged with each version
and `latest`. Everything the server keeps is in the `/data` volume.

### From a release archive

Each [release](https://github.com/samyfodil/musql/releases) has
`musql-cloud-<os>-<arch>` archives for Linux, macOS and Windows on amd64 and
arm64. Each archive holds the server, the `musql` CLI, the console and a
`config.example.yaml`:

```sh
tar xzf musql-cloud-linux-amd64.tar.gz && cd musql-cloud-linux-amd64
cp config.example.yaml config.yaml
./musql-cloud init --admin-email you@example.com
./musql-cloud
```

`make cloud TAGS=jitllm` builds the same server and CLI from source into
`bin/`.

## Give it an address

`public_url` is the address people and apps reach the server at. It is also the
issuer of its sign-in tokens, so sign-in redirects go there. It defaults to
`http://localhost:<port>`, which only works on the machine itself and only if
the port is mapped to the same number, as above.

To serve other machines, put the server behind HTTPS (a reverse proxy such as
Caddy or nginx) and set `public_url` to that address. The console signs in only
over https or on localhost: browsers compute the PKCE hash only in a secure
context, so over plain http to an IP address the Sign in button does nothing.
The proxy must pass WebSocket upgrades (Hrana's `wss://`) and request bodies of
about 6 MiB (the console's file uploads).

With Docker, mount your own config over the image's `/config.yaml`, keeping its
three paths:

```yaml
listen: ":8080"
public_url: "https://db.example.com"
data_dir: "/data"
console:
  dir: "/console"
```

```sh
docker run -d --name musql-cloud -p 8080:8080 -v musql-cloud:/data \
  -v "$PWD/config.yaml:/config.yaml:ro" ghcr.io/samyfodil/musql-cloud
```

The container runs as uid 65532, so the file must be readable by it. Every
other setting (snapshots, upload limits, how long a deleted database is kept,
AI SQL) is in DESIGN.md's [Configuration](DESIGN.md#configuration).

## Databases and apps

Sign in with the admin account. The admin creates the other accounts; there is
no self sign-up. Create a database in the console, then use its row's
**Copy URL** and **Create token**. The URL is
`<public_url>/db/<org>/<name>/`. Use it as copied, trailing slash included.

An app that uses a libSQL client needs only that URL and token:

```js
import { createClient } from "@libsql/client";

const db = createClient({
  url: "https://db.example.com/db/acme/app/",
  authToken: process.env.DB_TOKEN,
});
```

The same from the CLI:

```sh
./musql config set url https://db.example.com
./musql auth login                # signs in through the browser
./musql db create app
./musql db tokens create app      # -r for a read-only token, -e 7d to make it expire
./musql db shell app
```

`musql db import app.db` creates a database from an existing C SQLite or
`.musq` file, and `musql db export app --sqlite` writes it back out as a C
SQLite file. `musql --help` lists
the rest.

## A cluster

A node with no `peers` in its config is standalone. To make a cluster, give each
node the others:

1. Print each node's ID. This makes its key, `node.key`, in `data_dir`:

   ```sh
   docker run --rm -v musql-cloud:/data ghcr.io/samyfodil/musql-cloud -peer-id
   ```

   From an archive, run `./musql-cloud -peer-id`.

2. In each node's config, give the node its own name and location and list
   every other node under `peers`. All nodes share one `public_url`, behind a
   load balancer or geo DNS:

   ```yaml
   public_url: "https://db.example.com"
   node:
     name: "fra-1"
     location: "fra"
     p2p_listen: ["/ip4/0.0.0.0/tcp/4001"]   # the default
   peers:
     - name: "iad-1"
       location: "iad"
       addrs: ["/dns4/iad-1.example.com/tcp/4001"]
       peer_id: "12D3KooW…"
   ```

   With Docker, also publish the cluster port: `-p 4001:4001`.

3. Run `init` on one node only. The others receive the admin from it once they
   connect.

Nodes talk to each other over libp2p, and each node accepts only the peer IDs
in its config. Every node serves the console, the API and the databases placed
at its location.

A database lives on the nodes at its group's locations. Every org's `default`
group starts at the location of the node that created it. Add locations with
`musql group locations add default iad`, or on the console's Groups &
locations page. Nodes that share a location hold the same databases.

How a database replicates depends on its type:

- **Regular** (the default): raft elects one node per group, the master, to
  write the group's databases. Writes sent to any other node are forwarded to
  it. A commit returns once a majority of the group's nodes hold it, so losing
  the master loses no commit. `musql db create --fast` makes a database whose
  commits return as soon as the master has them; the other nodes copy them
  right after.
- **CRDT**: every node accepts writes, and changes merge last-writer-wins per
  column. Choose it with `type` when creating a database or a group through the
  API (`DatabaseService.Create`, `GroupService.Create`, in `proto/cloud/v1`).
  The CLI and the console create regular databases.

A standalone node joins a cluster in place: add `peers` to its config and
restart it. The details, including what a cluster refuses, are in DESIGN.md's
[Deployments](DESIGN.md#deployments-standalone-and-cluster).
