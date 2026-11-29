# superschematic-net-tailscale

`superschematic-net-tailscale` is SuperSchematic's zero-VM userspace Tailscale
companion binary built on `tailscale.com/tsnet`.

It runs with no root privileges and no `/dev/net/tun` device in two modes:

- **Sidecar mode (GCP Cloud Run):** joins an environment's managed tailnet,
  exposes deterministic loopback TCP forwards (`127.0.0.1:18000+`), optionally
  terminates inbound tailnet traffic, and serves `/readyz` on `healthAddr`.
- **In-container wrapper mode (Cloudflare Containers):** started with
  `--exec -- <app-command...>`, brings up `tsnet` and forwards first, spawns
  the application process, forwards `SIGTERM`/`SIGINT`, and closes the
  ephemeral Tailscale node cleanly on exit.

Multi-arch (`linux/amd64`, `linux/arm64`) OCI images are published alongside
each release at `ghcr.io/parable-work/superschematic-net-tailscale:v<version>`.
