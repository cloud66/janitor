# janitor

janitor is a Go CLI that deletes old cloud resources, such as servers, load balancers, disks and SSH keys.
`--clouds` takes a comma-separated list of `digitalocean`, `aws`, `vultr`, `hetzner` and `googlecloud`.

## Running it

A run is a mock run by default. It only shows what would happen.
A live run needs `--mock=false` (or `MOCK=false`) **and** `--yes`.

```sh
# mock run
janitor --action=delete --clouds=googlecloud

# live run
janitor --action=delete --clouds=googlecloud --mock=false --yes
```

The other clouds read `JANITOR_DO_PAT`, `JANITOR_AWS_ACCESS_KEY_ID` with `JANITOR_AWS_SECRET_ACCESS_KEY`, `JANITOR_VULTR_PAT` and `JANITOR_HETZNER_PAT`.

## Google Cloud setup

- `JANITOR_GCP_CREDENTIALS`: a service account key in JSON format. It is read from the environment only.
- `JANITOR_GCP_PROJECT` or `--gcp-project`: the project to clean, for example `my-project`. It must be the key's own project, otherwise janitor refuses to list or delete anything.

The service account needs these permissions:

- `list` and `delete` on `compute.instances`, `compute.disks`, `compute.globalForwardingRules`, `compute.targetHttpProxies`, `compute.targetHttpsProxies`, `compute.sslCertificates`, `compute.globalAddresses`, `compute.urlMaps`, `compute.backendServices`, `compute.httpHealthChecks` and `compute.instanceGroups`
- `get` on `compute.instances` and `compute.disks`
- `compute.globalOperations.get` and `compute.zoneOperations.get`

**Make a mock run first in any project, and read its output.**

## What gets deleted, and what is kept

On Google Cloud, a marker is `permanent`, `long` or `sample`.
It counts when it appears anywhere in a server or disk name.
For `permanent` and `long`, it also counts as the value of any label.
For `sample`, the only label that counts is `c66-stack`.

Cloud 66 drops everything up to the last slash of a stack name, so janitor cannot see the marker of a stack named `permanent/shop`.
To keep such a stack, put a label with the value `permanent` on its servers and their disks.
Every server and disk added to that stack later needs the label too.

| Marker | Server | Disk | Load balancer |
|---|---|---|---|
| `permanent` | kept | kept | kept, by label only (see below) |
| `long` | deleted after 5 days | no effect | no effect |
| `sample` | kept | kept | no effect |

- **Servers** without a marker are deleted after 0.38 days (about 9 hours). `--max-age-regular` and `--max-age-long` change both limits.
  janitor also keeps a server when Google would delete a disk along with it that is marked `permanent` or `sample`, or that janitor cannot check.
  For these disks the match is wider than above: `permanent` and `sample` count anywhere in the disk's name or in any label, its key included, so `env=sample` keeps the server.
  Only a live run checks this: a mock run still shows such a server as deleted.
- **Disks** are deleted when they are not attached and are older than one hour.
- **Load balancers** are deleted when they have no servers and are older than one hour. Only those with Cloud 66 part names (`lb<number>-...`) are considered.

A load balancer's name never shows its stack.
An empty one is kept only by a label with the value `permanent` on its reserved IP or on a forwarding rule.
When a listing is incomplete, or traffic goes to something janitor does not recognise, it cannot tell that a load balancer is empty and keeps it.
