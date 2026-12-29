# Air-Gapped Install

This guide is for orchestrator nodes with **no internet access at all**. If your target machines can reach the internet and you're comfortable installing rootless nerdctl yourself, follow [deploy.md](deploy.md) §1 directly instead — it's simpler and doesn't need the larger offline bundle described here.

Everything a target node needs — including the rootless container runtime itself (containerd, runc, CNI plugins, RootlessKit) — is fetched once on a machine that *does* have internet, bundled into a single tarball, and transferred to the air-gapped node. `install.sh` never makes a network call, and it never runs as root or invokes `sudo` — it refuses to run at all if launched as root. Everything it does is confined to the invoking user's own home directory and `systemd --user` scope.

## One command (x86_64, with internet access)

```bash
curl -fsSL https://raw.githubusercontent.com/eghansah/orchestrator/main/scripts/get.sh |
  sudo bash -s -- --ingressd-http 0.0.0.0:8080 --ingressd-https 0.0.0.0:8443 --no-ingressd-proxy-protocol
```

[`get.sh`](../scripts/get.sh) downloads the latest release, and nerdctl and
OpenBao from their own projects, checks each against a checksum, and runs the
installer: with `sudo` it prepares the host and installs for a user named `orch`;
the orchestrator does not run as root. The two address options make apps
reachable from other machines; leave them out to keep the ingress on `127.0.0.1`.
`--no-ingressd-proxy-protocol` lets browsers connect directly; leave it out only
if a proxy in front sends the PROXY protocol. Arguments go to
`install.sh`, so pass `--join …` to add a node, and pass any listen addresses
again when upgrading. To read the script before running it, download it first.
`ORCHESTRATOR_VERSION` picks a release.

To publish a release for it, attach the `make release` tarballs, the standalone
`ctl-<version>-<os>-<arch>` files and `checksums.sha256` to the GitHub release.

### Client only

A laptop or workstation that drives a cluster needs `ctl` and nothing else: no
runtime, no services, no root.

```bash
curl -fsSL https://raw.githubusercontent.com/eghansah/orchestrator/main/scripts/get-ctl.sh | bash
ctl --server HOST:PORT login
```

[`get-ctl.sh`](../scripts/get-ctl.sh) downloads the single static `ctl` for Linux
or macOS (amd64 or arm64), checks it against the release's `checksums.sha256`,
and puts it in `~/.local/bin` (`INSTALL_DIR` changes that). Run it again to
upgrade. `ORCHESTRATOR_VERSION` picks a release. Releases up to v0.4.2 have no
standalone client; their `ctl` is inside the node tarball. Windows is not
packaged, because `ctl` keeps its token in a file that must be readable by its
owner only, which Windows does not enforce.

## What the installer asks

Run in a terminal, `install.sh` asks for anything not given as an option:

| Question | Option | Notes |
|---|---|---|
| Data directory, node ID | `--data-dir`, `--node-id` | |
| Cluster role | `--bootstrap`, `--join` | Joining also asks for the join token and admin token |
| This node's IP | `--data-addr` | A list, shown when the machine has several addresses |
| Where apps are served | `--ingressd-http`, `--ingressd-https` | `127.0.0.1` (behind your own proxy), every interface, or one or more addresses (`1,3`) |
| Mesh overlay | `--mesh` | Needed for replicas to be served across nodes |
| Mesh address range | `--mesh-cidr` | Asked on the first node when the mesh is on; default `172.29.0.0/16`. Checked against this host's networks and asked again on an overlap. Fixed once the cluster has nodes; see [Choosing the address range](mesh-network.md#choosing-the-address-range) |
| Where the web console listens | `--web-addr` | This server only (`127.0.0.1`), every interface, or one or more addresses (`1,3`). The default is the address other nodes reach this node on (`--data-addr`), so the console listens where the cluster does; a re-run offers the address already in use |
| Web console over HTTPS | `--web-tls` | Offered as the default when the console is reachable from the network |
| LDAP / Active Directory sign-in | `--ldap-addr` and the other `--ldap-*` | See below |
| OpenBao | `--skip-openbao` | First node only |

### LDAP / Active Directory

```bash
./install.sh --ldap-addr dc1.corp.example:636 --ldap-tls \
  --ldap-bind-dn-template '%s@corp.example' \
  --ldap-group-dn 'CN=Orchestrator,OU=Groups,DC=corp,DC=example' \
  --ldap-base-dn 'DC=corp,DC=example' --ldap-user-filter '(sAMAccountName=%s)'
```

The settings are saved in `<data-dir>/ldap.conf` and kept on a re-run;
`--no-ldap` turns LDAP off. Without `--ldap-tls` the connection uses StartTLS.
The server's certificate is checked against the operating system's trust store,
so a corporate CA must be installed there (the console's Trusted CAs list does
not apply to LDAP). Give every node the same settings.

Then sign in as `admin` and add each person on the Users page, by the user name
they will type. Once an enabled user exists, the local `admin` password stops
working and only added users can sign in, with their directory password and a
one-time code. Test a login before closing your session. The admin token keeps
working for `ctl`.

## Installer zip (new box, with OpenBao)

Build on a machine with internet access (amd64 only):

```bash
make installer   # dist/orchestrator-installer-<version>-linux-amd64.zip
```

On the new box (Debian/Ubuntu or RHEL family, kernel 5.11+; the installer is tested in VMs on Debian 12, Debian 13 and Ubuntu 24.04, see [Testing the installer](#testing-the-installer-on-a-vm)):

```bash
unzip orchestrator-installer-*.zip && cd orchestrator-installer-*/
sudo bash prepare-host.sh orch      # one-time root setup; creates the user if missing
# copy the folder somewhere "orch" can read, then log in as orch (ssh, not su)
bash install.sh --bootstrap         # first node
```

Run in a terminal, `install.sh` asks for the data directory, node ID, cluster role, node IP, mesh, web HTTPS, OpenBao and Loki settings that you did not pass as options, then asks to proceed. On a re-run it offers the installed values as defaults. Use `--non-interactive` to ask nothing. Settings it does not ask about (such as listen ports) must be passed again on a re-run.

`prepare-host.sh` installs OS packages (uidmap/shadow-utils, iptables, openssl, curl, tar, unzip) from the host's own repositories. They are **not** in the zip, so an air-gapped box needs a mirror or install media.

On the bootstrap node, `install.sh` also installs OpenBao as a `systemd --user` service, shows 5 unseal keys and the root token **once**, and connects the orchestrator to it, including per-service workload secrets (to add them to an older install, see [openbao-setup.md](openbao-setup.md#per-service-workload-secrets)). After every reboot OpenBao is sealed: run `ctl bao unseal` three times, or use the web console. It is a single instance (back up `<data-dir>/openbao`), and joining nodes must be able to reach it on port 8200. Its server certificate expires after 825 days; to renew, delete `<data-dir>/openbao/tls/server.crt`, re-run `install.sh`, then `systemctl --user restart openbao` and unseal. Managed ingress certificates (PKI) are not set up; see [openbao-setup.md](openbao-setup.md).

The sections below describe the older `make offline-release` tarball, which has no OpenBao.

## 1. On a build machine (has internet)

```bash
make offline-release
```

This produces `dist/orchestrator-offline-<version>-linux-{amd64,arm64}.tar.gz` and `dist/checksums-offline.sha256`. Each tarball bundles:

- `orchestrator`, `ctl`, `proxyd` — the same binaries as the regular `make release` tarball
- `nerdctl-full-linux-<arch>.tar.gz` — a vendored copy of the upstream [nerdctl-full](https://github.com/containerd/nerdctl/releases) release (containerd, runc, CNI plugins, RootlessKit, `containerd-rootless-setuptool.sh`)
- `install.sh` and this doc
- `README.md`, `deploy.md`, `production.md`

The vendored nerdctl version and its checksum are pinned in [`mk/nerdctl-checksums.mk`](../mk/nerdctl-checksums.mk) — check that file to see exactly what shipped, independent of anything printed at build time. A maintainer bumps `NERDCTL_VERSION` in the `Makefile` and updates that checksum file together whenever the vendored version changes.

## 2. Transfer

Copy the tarball plus `checksums-offline.sha256` to each target node by whatever offline means you have (USB drive, internal file share, etc). Verify on arrival before extracting:

```bash
sha256sum -c checksums-offline.sha256
```

## 3. On each air-gapped node

```bash
tar xzf orchestrator-offline-<version>-linux-<arch>.tar.gz
cd orchestrator-offline-<version>-linux-<arch>
./install.sh [flags]
```

`install.sh` auto-detects that the vendored `nerdctl-full-linux-*.tar.gz` sits next to it and installs from that bundle — it does not need or attempt any network access.

### Flags

| Flag | Purpose |
|---|---|
| `--bootstrap` | Bootstrap a brand-new cluster (use once, on the first node) |
| `--join HOST:PORT` | Join an existing cluster through this node's gRPC address |
| `--join-token TOKEN` | Cluster join secret |
| `--node-id`, `--grpc-addr`, `--raft-addr`, `--web-addr`, `--ingress-addr`, `--ingress-tls-addr`, `--dns-addr`, `--data-dir`, `--admin-token`, `--namespace` | Map 1:1 to the orchestrator flags in [production.md's flag reference](production.md#flag-reference) — see there for full semantics |
| `--data-addr IP` | This node's IP, for traffic between nodes |
| `--ingressd-http ADDR`, `--ingressd-https ADDR` | Where apps are served (default `127.0.0.1:8080` and `:8443`); comma-separated for several |
| `--no-ingressd-proxy-protocol` | Accept plain HTTP/HTTPS on ingressd. By default it requires the PROXY protocol (HAProxy `send-proxy`) |
| `--nerdctl PATH` | Use this nerdctl binary instead of the vendored/auto-detected one |
| `--dry-run` | Print what would happen without doing it |
| `--skip-runtime-setup` | Don't touch the container runtime; assume nerdctl already works |

Run `./install.sh --help` for the full list.

## 4. Multi-node walkthrough

Same three-node topology as [deploy.md](deploy.md) §4-6, expressed as `install.sh` invocations instead of manual build+scp+hand-edited-unit-file steps.

**node1** (192.168.1.10):

```bash
./install.sh --bootstrap --node-id node1
```

The install prints the join token (also saved to `<data-dir>/join-token`) and, at
the end, the command to run on the next node.

**node2, node3:**

```bash
./install.sh --node-id node2 --join 192.168.1.10:7946
```

It asks for the join token and the admin token, which node1 keeps in
`<data-dir>/join-string` and `<data-dir>/admin-token`. To run without questions,
pass `--join-token` and `--admin-token`.

Each node listens on every interface and tells the others to reach it at its IP.
It detects that IP; on a machine with several, the installer asks which, or set
`--data-addr`. The first node's address is recorded when the cluster is created,
so choose it then.

Each run is idempotent — re-running `install.sh` with the same flags is safe. It restarts `orchestrator` and `proxyd` only when their binary or unit file actually changed, and only if they were already running (a stopped one is just started). On a cluster, upgrade the non-leader nodes first and the leader last: restarting the leader triggers a re-election, usually in under 2 seconds. Pass `--no-restart` to install without restarting; the services then keep running the old version until you run `systemctl --user restart orchestrator proxyd`.

## Uninstalling

As the user that installed it:

```bash
bash uninstall.sh --dry-run   # list what would be removed
bash uninstall.sh             # asks you to type "remove"
```

It removes the services, containers, volumes, images, the data directory
(with OpenBao and its secrets), the binaries and the container runtime that
`install.sh` set up. **This cannot be undone.** `--keep-data` keeps the data
directory and the volumes; `--yes` skips the question, for scripts.

It keeps a runtime that holds containers or volumes in another nerdctl
namespace, one that `install.sh` did not set up, `~/.config/orchestrator`
(`ctl`'s saved logins), and everything that needs root. To remove a node from a
cluster that keeps running, drain and remove it there first
(`ctl node drain ID`, then `ctl node rm ID`).

## Testing the installer on a VM

```bash
make installer         # build dist/orchestrator-installer-<version>-linux-amd64.zip
make test-installer    # install it on a fresh VM and check that it works
```

[`scripts/vmtest/run.sh`](../scripts/vmtest/run.sh) boots a cloud image under
QEMU/KVM (no root, no libvirt; it needs `qemu-system-x86_64`, `qemu-img`,
`genisoimage` and `/dev/kvm`). It runs `prepare-host.sh` and
`install.sh --bootstrap` as `orch`, checks that `orchestrator`, `containerd` and
`proxyd` are active, the web console answers and `nerdctl info` works, then runs
`install.sh` again to check that it is safe to repeat. The base image is
downloaded once, checked against the distribution's checksums, and cached in
`~/.cache/orchestrator-vmtest/`; each run uses a throwaway disk.

| Variable | Effect |
|---|---|
| `DISTRO=debian12` (default), `debian13`, `ubuntu2404` | Guest image |
| `INSTALL_ARGS='--mesh'` | Extra `install.sh` flags |
| `SCRIPTS_FROM_TREE=0` | Use the zip's own scripts. By default `install.sh`, `prepare-host.sh` and `install-openbao.sh` come from your checkout, so a script change is tested without rebuilding the zip |
| `KEEP=1`, `BOOT_ONLY=1` | Leave the VM running and print the ssh command, or only boot it |

On a failed install it prints the orchestrator's journal and any AppArmor
denials. Not covered: joining a second node, the mesh across hosts, upgrading an
existing install, and the RHEL family.

## Out of scope

`install.sh` sets up the rootless container runtime and the orchestrator/proxyd systemd services only, and does so entirely as an unprivileged user — it never runs as root and never shells out to `sudo`. A couple of one-time host settings are still genuinely root-only; `install.sh` only *checks* for them and, if missing, fails (or warns) with the exact command an administrator needs to run once, out-of-band:

- Cgroup v2 delegation (`cpu`, `memory`, `pids` controllers on the user slice) — required, `install.sh` fails with the `sudo` command to hand to an administrator if missing
- Lingering (`loginctl enable-linger`) so services survive logout — optional; `install.sh` warns but continues if it's not enabled
- Firewall rules — [deploy.md §3](deploy.md#3-configure-firewall)
- Host HAProxy for ports 80/443 — [deploy.md §9](deploy.md#9-deploy-proxyd-and-ingressd) (stays root-owned and manual, consistent with this project's usermode-only design)
- `ingressd` running directly on the host instead of as an auto-deployed container — see [docs/ingressd.service](ingressd.service) and [production.md](production.md)

## Recovering from a failed install

`install.sh` is safe to repeat: it skips what is done and restarts only services
whose binary or configuration changed. Fix the cause, then run it again with the same
flags. Answers you gave at the prompts are offered as defaults; settings it never
asks about (such as `--ingressd-http`) must be given again. Run it as `orch`,
logged in directly (ssh), from the folder you installed from.

| Where it stopped | What to do |
|---|---|
| Preflight (`newuidmap`, `/etc/subuid`, cgroup delegation) | Fix it as described under Troubleshooting, then run it again |
| The orchestrator keeps restarting | `systemctl --user status orchestrator` and `journalctl --user -u orchestrator -n 60`, fix what they name, run it again. A newer `install.sh` rewrites out-of-date unit files, so upgrading and running it again also repairs those |
| OpenBao, before it showed the keys (for example "needs an interactive terminal") | Run it again in a terminal |
| OpenBao, after it showed the keys, or "initialised but not connected" | See below |

### OpenBao is initialised but not connected

The keys are shown only once, so a second run cannot show them again. It needs
the root token you saved, and OpenBao must be unsealed (`ctl bao unseal`, three
times). Run `install.sh` again with the flags you used before. In a terminal it
asks for the token (typing is hidden, three tries) and checks it before going on.

Releases up to v0.2.3 do not ask and stop with "initialised but not connected".
Give them the token in the environment, which is also how to supply it without a
terminal or with `--non-interactive`:

```bash
read -rs -p 'OpenBao root token: ' BAO_TOKEN; echo; export BAO_TOKEN
bash install.sh --bootstrap       # with the flags you used before
unset BAO_TOKEN
```

If the root token is lost but you have three of the unseal keys, OpenBao can
issue a new one (`bao operator generate-root`; not tested here). If you have
neither, that OpenBao cannot be recovered, and the only way on is to start over
as below, which discards what it holds.

### Starting over on the same machine

There is no uninstall command. These steps tear down one node and leave the
user, `/etc/subuid` and lingering as they are, so `prepare-host.sh` does not
need to run again. Run them as `orch`. They move the data aside and do not
delete it:

```bash
export PATH=$HOME/.local/share/orchestrator/vendor/nerdctl-full/bin:$PATH
systemctl --user disable --now proxyd.service orchestrator.service openbao.service
containerd-rootless-setuptool.sh uninstall
rm -f ~/.config/systemd/user/{orchestrator,proxyd,openbao}.service
systemctl --user daemon-reload
stamp=$(date +%Y%m%d-%H%M%S)
mv ~/.local/share/orchestrator ~/.local/share/orchestrator.old-$stamp
mv ~/.local/share/containerd   ~/.local/share/containerd.old-$stamp
mv ~/.local/share/nerdctl      ~/.local/share/nerdctl.old-$stamp
```

Then run `install.sh` again for a fresh install. The data directory holds the
cluster state, the tokens and OpenBao's data, and the other two hold containers
and images. Delete the `.old-*` folders only once you are sure you do not need
them. The vendored nerdctl lives inside the data directory, so run the
`containerd-rootless-setuptool.sh uninstall` step before moving it. This tears
down only this node. In a cluster, the other nodes still know about it; how to
remove it from the cluster is not covered here and not tested.

Tested on VMs: on Ubuntu 24.04, an install that failed after OpenBao was
initialised, run again with and without `BAO_TOKEN`, and this reset followed by a
fresh install; on Debian 12, the token prompt with a wrong and then the right
token, and the same run with `--non-interactive`. Not tested: `bao operator generate-root`, a sealed OpenBao, a
failed join, and the RHEL family.

## Troubleshooting

**"newuidmap not found" / "no /etc/subuid entry"**

These must come from your OS's own trusted package (`shadow-utils` on Fedora/RHEL, `uidmap` on Debian/Ubuntu) or an existing `/etc/subuid`/`/etc/subgid` entry. `install.sh` deliberately does not install packages — stage the package through your normal air-gapped provisioning process (internal mirror, pre-baked image, etc.) and re-run.

**The orchestrator restarts in a loop; the install fails with "could not register the OpenBao CA ... Connection refused"**

`journalctl --user -u orchestrator` shows `nerdctl probe failed ... nsenter:
... Operation not permitted`. The units written by v0.2.2 and earlier set
`PrivateTmp=yes`, which on Ubuntu 24.04 and Debian 13 stops the orchestrator
entering rootlesskit's namespace. v0.2.3 no longer sets it. Run the v0.2.3
`install.sh` again: it rewrites the old unit files and restarts the services.
Then see [Recovering from a failed install](#recovering-from-a-failed-install) if
the OpenBao step still asks for a token. To repair by hand instead, delete the
`PrivateTmp=yes` line from `~/.config/systemd/user/orchestrator.service` and
`proxyd.service`, then `systemctl --user daemon-reload` and
`systemctl --user restart orchestrator proxyd`.

**"cgroup controllers ... are not delegated"**

`install.sh` cannot fix this itself — delegating cgroup controllers to a user slice is a root-only, host-wide systemd change. Have an administrator run the `sudo` commands printed in the error (writes `/etc/systemd/system/user@.service.d/delegate.conf` and reloads systemd), then re-run `install.sh`.

**`containerd-rootless-setuptool.sh install` fails**

Check `journalctl --user -u containerd -n 50`. Common causes: `XDG_RUNTIME_DIR` not writable (usually means lingering isn't enabled yet, or you're in an `su`/`sudo` shell rather than a real login session for the target user), or cgroup v2 delegation missing (see above).

**Which mode did install.sh use?**

It prints `mode: offline` or `mode: online` as its first line of output.

**Re-running safely**

`install.sh` is idempotent: preflight checks, the runtime bundle extraction, and systemd unit installation are all skipped or no-ops when already satisfied. Re-run any time with the same or updated flags.
