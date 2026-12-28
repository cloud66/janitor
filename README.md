# janitor

janitor is a Go CLI that deletes old cloud resources, such as servers, load balancers, disks and SSH keys.
It is meant for test accounts, where it is fine to lose anything that nobody has marked.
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
When one of the two AWS values is empty, janitor uses whatever AWS login the machine has.

| Setting | Default | Meaning |
|---|---|---|
| `--max-age-regular` or `MAX_AGE_NORMAL` | 0.38 | days until an unmarked server is deleted (0.38 is about 9 hours) |
| `--max-age-long` or `MAX_AGE_LONG` | 5 | days until a server marked `long` is deleted, never sooner than an unmarked one |
| `--ssh-keys-keep-count` or `SSH_KEYS_KEEP_COUNT` | 10 | number of generated SSH keys to keep |

janitor stops before it touches any cloud when one of these cannot be read, when an age limit is not above 0, or when there are stray words between or after the flags.

## What is kept on DigitalOcean, AWS, Vultr and Hetzner

On these clouds, every server that is old enough and not marked is deleted, whoever made it. The same goes for load balancers without servers and for disks that are not attached, once they are an hour old. janitor leaves disks on AWS alone.

- `permanent` and `long` count as a whole word in the name or in the value of a tag. `my-permanent-app` counts, `mypermanentapp` does not.
- The key of a tag does not count. A bare tag `permanent` or a tag `permanent=true` protects nothing on these clouds, but `keep=permanent` does (`keep:permanent` on DigitalOcean).
- `long` only gives a server more time. A disk or load balancer marked `long` is deleted like any other.
- `sample` counts only in the value of the tag `c66-app` or `C66-STACK`, which hold the stack's name. On AWS, Cloud 66 sets that tag on load balancers but not on servers, so there `sample` protects load balancers only.
- Cloud 66 sets these tags when it creates a server. Renaming a stack later does not change them.
- A slash hides a marker: a stack named `permanent/shop` is not protected. Cloud 66 leaves out everything up to the last slash in names and tags. AWS servers keep the full name, but there a slash does not separate words.
- On DigitalOcean, the load balancers that Cloud 66 makes for a stack have a random name and no tags. An empty one is deleted, whatever its stack is called.

## Google Cloud

This section is about Google Cloud only.

### Setup

- `JANITOR_GCP_CREDENTIALS`: a service account key in JSON format. It is read from the environment only.
- `JANITOR_GCP_PROJECT` or `--gcp-project`: the project to clean, for example `my-project`. It must be the key's own project, otherwise janitor refuses to list or delete anything.

The service account needs these permissions:

- `list` and `delete` on `compute.instances`, `compute.disks`, `compute.globalForwardingRules`, `compute.targetHttpProxies`, `compute.targetHttpsProxies`, `compute.sslCertificates`, `compute.globalAddresses`, `compute.urlMaps`, `compute.backendServices`, `compute.httpHealthChecks` and `compute.instanceGroups`
- `get` on `compute.instances` and `compute.disks`
- `compute.globalOperations.get` and `compute.zoneOperations.get`

### Only what has a `c66-stack` label is deleted

janitor deletes a server, a disk or a load balancer only when it has the label `c66-stack`, with the name of its stack as the value.
Everything else is kept and shown as `skipped (no c66-stack label)`: VMs made by hand, VMs registered with Cloud 66, extra data disks, everything from before Cloud 66 set this label, and anything that Cloud 66 made but could not label.
janitor never cleans up that last group, and shows it with the same reason as a VM made by hand.
A VM made from a machine image of a Cloud 66 VM is not kept: Google copies the labels too, unless others are given when it is made, so janitor deletes it like the original.
**Until Cloud 66 sets the label, janitor deletes nothing on Google Cloud.**

What the label has to look like:

- It holds the name that the stack had when the resource was made. Cloud 66 sets it once, as on the other clouds.
- A character that Google does not allow in a label becomes a dash. No part of the name is left out: `permanent/shop` becomes `permanent-shop`.
- A value of 63 characters, Google's limit, counts as cut off. janitor keeps the resource, because the missing part could have said `permanent`.
- A load balancer carries it on its reserved IP. A label on a forwarding rule is not enough, because Cloud 66 replaces that rule when SSL changes.

**Renaming a stack to `permanent` later does not protect what it already has.** Neither does putting a permanent application on a cluster that has another name.
In both cases, add the label `permanent=true` by hand to the servers, their disks and the reserved IPs of the load balancers.
On a cluster with another name, every server that is added later needs that label too, and so do its disks.

### What is kept in spite of the label

The markers `permanent`, `long` and `sample` count anywhere in the name of a server or disk, and anywhere in a label, its key included. `permanent=true` and `env=sample` both work.

| Marker | Server | Disk | Load balancer |
|---|---|---|---|
| `permanent` | kept | kept | kept |
| `long` | deleted after the long limit | no effect | no effect |
| `sample` | kept | kept | kept |

For a load balancer, only the labels of its reserved IP and forwarding rules count, because its name never shows its stack.

### What is deleted

- **Servers** with the label and without a marker, once they are older than the regular limit.
  janitor keeps a server when Google would delete a disk along with it that has no `c66-stack` label, is marked `permanent` or `sample`, or cannot be checked.
- **Disks** with the label that are not attached, one hour after they were made or last detached.
  Google deletes a disk's instant snapshots with it, whatever their labels.
- **Load balancers** with the label that have no servers, once their newest part is older than one hour. Their reserved IP is released.
  That hour is the age of the load balancer, not the time it has been empty: **one run that finds an old load balancer without servers deletes it**, also when its only server is just being replaced.
  When a listing is incomplete, or something other than its own servers could answer visitors, janitor cannot tell that it is empty and keeps it.
  The reserved IP goes last. If a delete fails halfway, the IP stays and the next run finishes the job, but only while the load balancer still has no servers and nobody has marked it.
  When a server has joined in the meantime, the load balancer is already broken and usually no longer answers visitors. Later runs show it as `LIVE`, and finish the job only once it has no servers again.

### Before the first live run

**Make a mock run first in any project, and read its output.** It differs from a live run in two ways:

- A live run deletes servers first, so a load balancer or disk that the mock run shows as in use by those servers can be deleted in the same run or the next one.
- Only a live run checks the disks that would go along with a server, so the mock run can show a server as deleted that a live run keeps.

Do these steps in this order before Google Cloud joins a scheduled job, because a job that already runs with `--yes` is live from its first run:

1. Cloud 66 sets the label on everything it creates.
2. Check in the project that servers, disks and reserved IPs of permanent stacks have a label with `permanent` in it. Add `permanent=true` where a stack was renamed after they were made.
3. Make a mock run and read it.
