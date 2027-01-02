# Setting up a public server

One Ubuntu server, x86_64, with apps on port 443 and everything else reachable
only over [Tailscale](https://tailscale.com). Replace `example.com` with your
domain.

> **How far this is tested.** The orchestrator, `ingressd` and Tailscale node
> addresses have been run together on one Linux machine. The installer itself
> is tested end to end on fresh Debian 12, Debian 13 and Ubuntu 24.04 VMs
> ([install.md](install.md#testing-the-installer-on-a-vm)). This guide as a whole
> has not been followed on a fresh server; the firewall, HAProxy,
> `certbot`, `tailscale serve` and Cloudflare Tunnel steps are untested (the
> HAProxy configuration passes a syntax check).

## 1. Tailscale and firewall

Install Tailscale, then:

```bash
sudo tailscale up
sudo ufw allow in on tailscale0
sudo ufw allow 443/tcp
sudo ufw enable
```

Check that SSH works over the server's Tailscale address before closing your
current session, or you can lock yourself out.

## 2. Install

```bash
curl -fsSL https://raw.githubusercontent.com/eghansah/orchestrator/main/scripts/get.sh | sudo bash
```

It installs under a user named `orch`. Answer:

| Question | Answer |
|---|---|
| Cluster role | first node of a new cluster |
| This node's IP | the `tailscale0` address |
| Where apps are served | this server only, behind your own proxy |
| Mesh overlay | no; yes if you will add nodes and run replicas |
| Serve the web console over HTTPS | no |
| Install the bundled OpenBao | yes |

Save the OpenBao unseal keys and root token: they are shown once. After every
reboot, OpenBao starts sealed; run `ctl bao unseal` three times, entering a
different key at each prompt, or unseal it in the web console.

The node's address is recorded when the cluster is created, so choose it now if
you may add nodes later.

## 3. Web console

It listens on `127.0.0.1:7948`. To reach it from your tailnet, with HTTPS
certificates enabled in your Tailscale settings:

```bash
sudo tailscale serve --bg --https=7948 http://127.0.0.1:7948
```

The user is `admin`; the password is in
`/home/orch/.local/share/orchestrator/web-password`.

## 4. Port 443

The orchestrator does not run as root, so `ingressd` listens on 8443. Put one of
these in front of it.

### HAProxy

HAProxy holds the certificates visitors see and passes every host to `ingressd`,
which routes by name. Add to `/etc/haproxy/haproxy.cfg`:

```
frontend https
    mode http
    bind :443 ssl crt /etc/haproxy/certs/
    http-request set-header Host %[req.hdr(host),field(1,:),lower]
    http-request del-header X-Forwarded-For
    option forwardfor
    default_backend ingressd

backend ingressd
    mode http
    server ingressd 127.0.0.1:8443 ssl verify none sni req.hdr(host) send-proxy
```

`send-proxy` is required: `ingressd` refuses connections without it, and it
passes on the visitor's address. `send-proxy-v2` works too.

**If HAProxy was already forwarding to `ingressd` without it** (for example
after upgrading from a version before v0.5.0), every HTTPS request fails while
all workloads show as running, and `ingressd` logs "Received something which
does not look like a PROXY protocol header". Add `send-proxy-v2` to the end of
each `server` line that points at `ingressd`, then:

```bash
sudo systemctl reload haproxy
ctl doctor          # the proxy-protocol check should pass
```

`verify none` is acceptable only because this connection never leaves the server.

Each `.pem` file in `/etc/haproxy/certs/` holds a certificate's full chain
followed by its key. With port 80 closed, use `certbot` with a DNS challenge. A
wildcard certificate means new apps need no new certificate. With your DNS
provider's `certbot` plugin, renewal is unattended if a deploy hook rebuilds the
file, for example `/etc/letsencrypt/renewal-hooks/deploy/haproxy.sh`:

```bash
#!/bin/sh
set -e
umask 077
cat "$RENEWED_LINEAGE/fullchain.pem" "$RENEWED_LINEAGE/privkey.pem" \
  > "/etc/haproxy/certs/$(basename "$RENEWED_LINEAGE").pem"
systemctl reload haproxy
```

Make it executable. It runs on renewal only, so build the first file by hand.

With more than one node, list each node's `ingressd` in the backend, and set
"where apps are served" to the Tailscale address on the other nodes:

```
    balance roundrobin
    server node1 127.0.0.1:8443    ssl verify none sni req.hdr(host) send-proxy check no-check-ssl
    server node2 100.64.0.2:8443   ssl verify none sni req.hdr(host) send-proxy check no-check-ssl
```

### Cloudflare Tunnel

No open ports and no certificates to renew; Cloudflare decrypts your traffic. Do
not allow 443 in the firewall. `cloudflared` does not send the PROXY protocol,
so re-run the installer with `--no-ingressd-proxy-protocol`. For each app, in the `cloudflared` configuration:

```yaml
ingress:
  - hostname: shop.example.com
    service: https://127.0.0.1:8443
    originRequest:
      originServerName: shop.example.com   # ingressd refuses unknown names
      noTLSVerify: true                    # local hop only
  - service: http_status:404
```

## 5. Deploy an app

Add the domain in the web console (its own certificate there is only used
between your proxy and `ingressd`), then deploy a file naming it: see
[apps.md](apps.md). From your own machine:

```bash
ctl --server <server-tailscale-ip>:7946 login   # compare the pin with the node's log
ctl --server <server-tailscale-ip>:7946 deploy -f compose.yaml
```

The token is in `/home/orch/.local/share/orchestrator/admin-token`; set it as
`ORCHESTRATOR_TOKEN`. It controls the whole cluster.

## Adding a node

Install Tailscale on it, run the installer, choose "join an existing cluster" by
passing `--join <first-node-tailscale-ip>:7946`, and give it the join token and
admin token from the first node:

```bash
curl -fsSL https://raw.githubusercontent.com/eghansah/orchestrator/main/scripts/get.sh |
  sudo bash -s -- --join <first-node-tailscale-ip>:7946
```

Use one node or three: with two, losing either stops changes to the cluster.
OpenBao stays on the first node.

## Known limits

- A request whose `Host` includes a port, such as `shop.example.com:8443`, gets
  a 502. The HAProxy configuration above strips it.
- Visitors' addresses are not passed through a TCP-only forwarder.
