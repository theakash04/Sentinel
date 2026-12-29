# Serverless watchdog: Cloudflare, AWS Lambda, Netlify, Vercel

Every host follows the same three steps:

1. **Settings.** From a checkout of the repository:
   ```sh
   cp deploy/watchdog/.env.example deploy/watchdog/.env && chmod 600 deploy/watchdog/.env
   ```
   Fill in the Telegram bot and, if you like, a dashboard password.
   [All settings](where-to-run.md#settings).
2. **Deploy**, as described for your host below. You get a URL.
3. **Add your machines.** On each one:
   ```sh
   sudo sentinel watchdog connect https://<watchdog>
   ```
   Add the line it prints to `.env`, load the settings again (below), then run
   `sudo sentinel watchdog test` on the machine.

Then go through [Is it working?](where-to-run.md#is-it-working).

The TypeScript hosts need Node.js 22.19 or newer. Run their commands in
`watchdog/worker`, after `npm ci`.

## Cloudflare Workers

Free, and the simplest option.

```sh
npx wrangler login
npx wrangler deploy --secrets-file ../../deploy/watchdog/.env
```

- **After a change** in `.env`: run the second line again.
- **Remove a machine:** `npx wrangler secret delete MACHINE_WEB_1`, and delete its line.
- **Logs:** `npx wrangler tail`, or in the dashboard.

**Updating from a version that used a KV namespace:** `git pull`, `npm ci`, and deploy.
Your secrets stay valid, also the ones in JSON form. The history starts again, so you
get the "watchdog is running" message once. You can delete the old KV namespace.

## AWS Lambda

```sh
deploy/lambda/deploy.sh eu-central-1
```

Needs the AWS CLI (signed in), Go and zip. It creates the function with a public URL,
a private S3 bucket for the state, and a schedule that checks every 5 minutes.

- **After a change** in `.env`: run it again.
- **At most about 15 machines:** Lambda limits all settings together to 4 KB.
- **Dashboard:** Lambda URLs may not pass on the header that makes a browser ask for
  the password. The page then shows its own login form.
- **Remove it:** `aws cloudformation delete-stack --stack-name sentinel-watchdog`. The
  bucket with the state is kept; delete it yourself.

## Netlify

```sh
npx netlify-cli login
npx netlify-cli sites:create                                  # once
npx netlify-cli env:import ../../deploy/watchdog/.env
npx netlify-cli deploy --prod
```

- **After a change** in `.env`: run the last two lines again. Functions only see new
  settings after a deploy.
- The schedule (every 10 minutes) only runs for the production deploy.

## Vercel

The free plan runs scheduled jobs **once a day at most**. That is too rarely for a
dead-man switch, so an uptime monitor on `/status` is not optional here.

1. `npx vercel link`
2. In the Vercel dashboard, add **Upstash Redis** from the marketplace to the project.
   It sets `KV_REST_API_URL` and `KV_REST_API_TOKEN`.
3. Under *Settings → Environment Variables*, choose **Import .env** and pick
   `deploy/watchdog/.env`.
4. `npx vercel deploy --prod`
5. Point a free uptime monitor at `https://<watchdog>/status`, every 5 to 15 minutes.

- **After a change:** update the variable and deploy again.
- If the project has *Deployment Protection* on, turn it off for production.
  Otherwise neither your machines nor the monitor get through.

## How it stays reliable

Serverless hosts stop a process whenever they like, so the watchdog keeps nothing in
memory that matters. Its state is one document that is only saved if nobody changed it
in the meantime, and an alert stays in it until Telegram has accepted the message
(for up to 24 hours). In the worst case you get an alert twice.

`/tick` needs no password: it only runs checks that are due, at most once a minute per
process, and reveals nothing.
