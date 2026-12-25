# Contributing

Rewind is Go 1.27 and mostly the standard library. It depends on three sibling projects,
at their tagged releases: [ARK](https://github.com/Vasant18/ARK) (a store backend),
[WAYNE](https://github.com/Vasant18/Wayne) (the agent runtime) and
[VEIL](https://github.com/Vasant18/Veil)'s control plane (anchors).

```sh
make test              # go vet and go test -short ./... (a minute or two)
go test ./...          # adds the longer cases
go test -race -short . ./vault ./cmd/rewind    # before you send a change
```

The scripts in `scripts/` run real processes. [RUNNING.md](RUNNING.md) lists what each
needs and the ports it uses. `scripts/vault-docker.sh` needs Docker and runs offline.

## Working with the sibling projects

To change a sibling and try the change here, clone the repositories side by side and use a
workspace file that is not committed:

```sh
cd ~/src            # Rewind, ark, wayne and veil cloned here
go work init ./Rewind ./ark ./wayne ./veil/controlplane
```

`go.work` is in `.gitignore`. The module paths stay lowercase
(`github.com/Vasant18/ark`), whatever the repository's name.

## Changes

- Small and focused, with a test that fails without the change. For anything a hostile
  input can reach (a path, a log line, a record), a fuzz target or a case in the rogue suite.
- Describe what changed and why in the commit subject, in plain words.
- Keep comments to the non-obvious reason; the code says what it does.
- Security issues: see [SECURITY.md](SECURITY.md).
