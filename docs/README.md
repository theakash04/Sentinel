# Sentinel documentation

## Deployment: start here

| Doc | For |
|---|---|
| [deployment/where-to-run.md](deployment/where-to-run.md) | Every place the agent and the watchdog can run, and all watchdog settings |
| [deployment/raspberry-pi.md](deployment/raspberry-pi.md) | Every Raspberry Pi, 32-bit ones included |
| [deployment/docker.md](deployment/docker.md) | Containers: Docker, NAS, Kubernetes, Fly.io, Cloud Run |
| [deployment/serverless.md](deployment/serverless.md) | The watchdog on Cloudflare Workers, AWS Lambda, Netlify or Vercel |
| [deployment/production.md](deployment/production.md) | Deploying to real servers: release, watchdog, agent install, go-live checklist, operations |
| [deployment/watchdog-vps.md](deployment/watchdog-vps.md) | Setting up the watchdog on a VPS, step by step: installer, setup wizard, registering servers |
| [deployment/development.md](deployment/development.md) | Building, testing and running the whole stack locally, with no root, Drive or Telegram |

## Guides

| Doc | For |
|---|---|
| [guides/telegram.md](guides/telegram.md) | Bot setup, messages, commands, security model |
| [guides/watchdog.md](guides/watchdog.md) | The dead-man switch: rules, dashboard, heartbeat protocol |
| [guides/recovery-runbook.md](guides/recovery-runbook.md) | Every restore path, including total server loss |

## Security

| Doc | For |
|---|---|
| [security/encryption.md](security/encryption.md) | What Google sees, how encryption works, why the password matters |
| [security/threat-model.md](security/threat-model.md) | Who can do what, and what Sentinel does about it |

## Architecture

| Doc | For |
|---|---|
| [architecture/design.md](architecture/design.md) | Product and architecture design, plus implementation notes |

Example configs live in [`../examples/`](../examples/).
