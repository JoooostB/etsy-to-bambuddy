# etsy-to-bambuddy

Puts paid Etsy orders on the [Bambuddy](https://github.com/maziggy/bambuddy) print queue.

> The term 'Etsy' is a trademark of Etsy, Inc. This application uses the Etsy API
> but is not endorsed or certified by Etsy, Inc.

Every 5 minutes it reads the paid, unshipped orders of your own shop. Each order
line becomes a Bambuddy batch, labelled with the order number, with the print in
the ordered quantity. Jobs wait for a manual start unless `QUEUE_MANUAL_START=false`.

- Reads orders and nothing else: the only Etsy permission it asks for is `transactions_r`.
- Never decodes, logs or stores buyer names, addresses or messages.
- Never queues an order line twice, also not after a crash or restart.
- One small Go binary with no dependencies outside the standard library.

Tested with Bambuddy 1.4.0. Slicing per order needs 1.4.1.

## Getting started

1. Create a Seller App in the [Etsy developer portal](https://www.etsy.com/developers/your-apps)
   with callback URL `https://localhost/etsy-to-bambuddy/callback`. Everyone who runs
   etsy-to-bambuddy uses their own app and their own keys.
2. Start the container next to Bambuddy:

   ```yaml
   services:
     etsy-to-bambuddy:
       image: ghcr.io/joooostb/etsy-to-bambuddy:latest
       restart: unless-stopped
       read_only: true
       cap_drop: [ALL]
       security_opt: ["no-new-privileges:true"]
       environment:
         ETSY_KEYSTRING: ${ETSY_KEYSTRING}
         ETSY_SHARED_SECRET: ${ETSY_SHARED_SECRET}
         BAMBUDDY_URL: http://bambuddy:8000
         LISTEN_ADDR: 0.0.0.0:8080
       ports:
         # Keep 127.0.0.1: the login page has no password.
         - 127.0.0.1:8080:8080
       volumes:
         - etsy-to-bambuddy:/state
   volumes:
     etsy-to-bambuddy:
   ```

3. Open <http://localhost:8080/login> and follow the steps. After allowing access
   the browser ends on an error page, because nothing runs on that address. Paste
   the address of that page into the form.

You log in again only if Etsy revokes access or the bridge was down for 90 days.

On Kubernetes, run it as a StatefulSet with one replica and a small volume on
`/state`. Leave `LISTEN_ADDR` alone, use `/etsy-to-bambuddy -healthcheck` as an exec
probe and log in through `kubectl port-forward <pod> 8080`.

## Linking a product

Give the listing (or each variation) a SKU on Etsy, and give the sliced file in
Bambuddy the tag `sku:<SKU>`. Case does not matter. A product with several parts
is one 3MF with several plates: all plates are queued.

If each plate is a variant instead, give the file one tag per variant and end it
with the plate number: `sku:<SKU>#<plate>`, for example `sku:VASE-RED#2`. The SKU
on Etsy stays `VASE-RED`.

For products that are often ordered in numbers, add plates with several pieces to
the same file and tag them `sku:<SKU>#<plate>x<pieces>`. With `sku:VASE#1` and
`sku:VASE#2x3`, an order of 4 becomes one print of plate 2 and one of plate 1.

### Slicing per order

With a [slicer API](https://github.com/maziggy/bambuddy) connected to Bambuddy you
can put the same tags on the project (`.3mf`) instead of on the sliced file
(`.gcode.3mf`). The bridge then has the ordered quantity sliced onto as few beds as
possible: if 3 fit on a bed, an order of 8 becomes two prints of 3 and one of 2.
Plates with several pieces are no longer needed.

- The settings saved in the project are used: printer, filament, bed type and all.
  Save it in Bambu Studio exactly as you want it printed.
- Above one copy Bambu Studio arranges the bed itself. A single copy stays where
  you put it.
- Sliced files stay in the folder of the project, as `<name> - plate 2 x3 [4].gcode.3mf`,
  and are used again. To change a product, upload the new project and move the tag.
- If slicing fails, nothing of that order line is queued and you get a notification.

Move the tag, do not copy it: a SKU that is on both files is refused.

### Good to know

With no file, or more than one, for a SKU nothing is queued and you get a
notification. Add or fix the tag and the next poll picks the order up.

- Orders placed before the first login are ignored.
- Personalisation texts are not read. Check those orders on Etsy before you start the print.
- A cancelled order gives a notification; remove the prints yourself.

## Configuration

| Variable | Default | |
|---|---|---|
| `ETSY_KEYSTRING`, `ETSY_SHARED_SECRET` | required | Etsy app credentials |
| `ETSY_REDIRECT_URI` | `https://localhost/etsy-to-bambuddy/callback` | must match the Etsy app |
| `BAMBUDDY_URL` | `http://bambuddy:8000` | |
| `BAMBUDDY_API_KEY` | | only if Bambuddy has authentication on; slicing also needs rights to upload and edit library files |
| `HA_WEBHOOK_URL` | | Home Assistant webhook; without it problems are only logged |
| `POLL_INTERVAL` | `5m` | |
| `QUEUE_MANUAL_START` | `true` | `false` lets prints start on their own |
| `MAX_QUANTITY` | `20` | larger order lines are left to you |
| `SKU_TAG_PREFIX` | `sku:` | |
| `STATE_DIR` | `/state` | holds the refresh token, shop id and start date |
| `LISTEN_ADDR` | `127.0.0.1:8080` | health check and login page; do not expose it, it has no password |
| `LOG_LEVEL` | `info` | |

## Notifications (optional)

Without this, problems such as an unknown SKU or an expired login only show up in
the logs. Nothing else depends on it.

To see them in Home Assistant, add one automation. It shows the problems and also warns when the bridge has gone quiet
for 30 minutes. Use a long random webhook id (`openssl rand -hex 32`) and set
`HA_WEBHOOK_URL` to `https://<home assistant>/api/webhook/<id>`.

```yaml
alias: etsy-to-bambuddy
mode: restart
triggers:
  - trigger: webhook
    webhook_id: REPLACE_WITH_RANDOM_ID
    allowed_methods: [POST]
    local_only: true
  - trigger: homeassistant
    event: start
actions:
  - if: "{{ trigger.platform == 'webhook' and trigger.json.kind != 'heartbeat' }}"
    then:
      - action: persistent_notification.create
        data:
          notification_id: "{{ trigger.json.id }}"
          title: "{{ trigger.json.title }}"
          message: "{{ trigger.json.message }}"
  # Every event restarts this automation, and with it the countdown.
  - delay: "00:30:00"
  - action: persistent_notification.create
    data:
      notification_id: etsy-to-bambuddy-silent
      title: etsy-to-bambuddy is silent
      message: No successful poll for 30 minutes, so new orders are not being queued.
```

Add a `notify.mobile_app_...` action next to each `persistent_notification.create`
to get them on your phone.

## Releases

[semantic-release](https://semantic-release.gitbook.io) publishes from `main`, for
amd64 and arm64, based on [Conventional Commits](https://www.conventionalcommits.org):
`fix:` gives a patch, `feat:` a minor, `feat!:` a major, and `chore:` or `docs:`
no release. Renovate merges dependency updates on its own once the build is green;
Go and base image updates are released as a patch.

## License

[MIT](LICENSE)
