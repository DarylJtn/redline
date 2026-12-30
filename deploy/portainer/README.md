# Portainer deployment

Push to `working`. GitHub runs the tests, publishes
`ghcr.io/daryljtn/redline:latest`, then updates the `deploy` branch. Portainer watches
that branch, downloads the new image and restarts Redline.

**An update restarts Redline, which fails any running job.** Push when nothing important
is running. Before a change that alters the database, copy the data folder: going back to
an older image does not undo database changes.

## First-time setup

1. Turn on GitHub Actions for the fork, push, and wait for **Home server image** to pass.
2. If the package is private, add `ghcr.io` in Portainer under **Registries** with a
   token that can only read packages.
3. With no job running, stop the old `redline` container and rename it to `redline-old`.
4. Add a stack named `redline-home` (Portainer refuses `redline` while the old container
   exists) from this Git repository, branch `deploy`, path
   `compose.yaml`. Set `REDLINE_LAN_IP`, `REDLINE_DATA_DIR` and `REDLINE_WORKSPACE_DIR`.
   Turn on **GitOps updates** with **Polling** and **Re-pull image**.
5. Watch the stack for two polls while no job is running, to check that Portainer does not
   restart Redline without a new version.
6. Once Redline works, remove `redline-old`. Never run both: they share the same data.

## Go back to an older version

Set `REDLINE_TAG` on the stack to that version's full commit hash and redeploy. Remove it
to follow `latest` again.

`api.lan_http_host` in `redline.yaml` must match `REDLINE_LAN_IP`. The dashboard is at
`http://<REDLINE_LAN_IP>:7436/`. Use this only on a trusted LAN, because HTTP sends the
session cookie without encryption.

To sign in from a browser, set a password once, then open the dashboard and enter it:

```bash
docker exec -it redline redline --config /data/redline.yaml password set
```

Use a password you use nowhere else, because HTTP sends it without encryption. Run the same command
to replace a forgotten one.

To connect a browser without a password, have an owner call `POST /v1/pairing` from inside the container, then
open `http://<REDLINE_LAN_IP>:7436/pair#pairing_token=<one-time-token>`. Treat the pairing
token as a credential. It expires after ten minutes.
