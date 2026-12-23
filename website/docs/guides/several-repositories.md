---
title: Several repositories
---

# Several repositories

One server can deploy the stacks of several git repositories, for example one
per project. `repo` in `/etc/minato/config.yml` is the main one, `repos` holds
the others.

```bash
sudo minato server repo add shop git@github.com:you/shop-infra.git
```

It adds the repository to the configuration and prints a deploy key: a git host
accepts a deploy key on a single repository, so each one has its own. Then:

1. add the deploy key to the repository,
2. add the age key of the server (`sudo minato server info`) to
   `secrets.recipients` in its `.minato.yml`,
3. apply with `sudo systemctl restart minato`.

An existing server needs no migration: its stacks belong to the main repository
and are not redeployed.

## Names

Stack names and compose project names are unique on the server. Commands,
deploy folders and webhook URLs are the same whatever the repository:
`minato logs shop`, `/hooks/shop/release`.

If two repositories define the same stack, it stays with the one that deployed
it first. The other definition is ignored and `minato status` says so: rename
its folder.

## Syncs

- All repositories are synced every `repo.poll`, on `minato sync` and on
  `/hooks/sync`. One that fails does not stop the others.
- A stack webhook only pulls the repository of its stack.
- `minato secrets set shop KEY` commits to the repository of the stack. The
  shared file of an additional repository is `@shared:shop`.

## Move or remove

To move a stack, delete it from a repository and add it to the other. With
`prune: false` it is taken over while running. With `prune: true` it can be
taken down before the next sync deploys it again.

The stacks of a repository removed from `repos` are treated like stacks removed
from git: taken down with `prune: true`, otherwise left running as `orphaned`.

## Security

Write access to any of the repositories is root access to the server, and they
all share its age key. Only add repositories you trust equally.
