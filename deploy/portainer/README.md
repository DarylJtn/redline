# Portainer deployment

Create the data and workspace directories on the Docker host. Copy
`config.example.yaml` to `redline.yaml` in the data directory, and set
`api.lan_http_host` to the same private IPv4 address as `REDLINE_LAN_IP`.
The data directory must be writable by the container with owner-only permissions.

Deploy `deploy/portainer/compose.yaml` from the repository in Portainer. Set
`REDLINE_LAN_IP`, `REDLINE_DATA_DIR` and `REDLINE_WORKSPACE_DIR` in the stack.
The dashboard is available at `http://<REDLINE_LAN_IP>:7436/`. Use this option
on a trusted LAN because HTTP sends the session cookie without encryption.

To connect a browser, have an owner call `POST /v1/pairing` on the service
from inside the container, then open
`http://<REDLINE_LAN_IP>:7436/pair#pairing_token=<one-time-token>` in the browser.
Treat the pairing token as a credential. It expires after ten minutes.
