# Home Assistant

Use playback events to call a Home Assistant service, read entity states, or propose a scene from Ask Ether. Ether asks for approval before running the scene tool.

## Setup

From a checkout, assemble a standalone directory with the current SDK before packing. Choose a new output directory for each build.

```sh
python3 sdk/examples/home-assistant/stage.py ./dist/home-assistant
ether plugin pack -o ./dist/home-assistant.etherpkg ./dist/home-assistant
ether plugin check ./dist/home-assistant.etherpkg
```

Install the package as a remote plugin in Ether. Configure the Home Assistant URL and a long-lived access token in its settings. Enter mappings such as `scene.turn_on scene.movie` for each event you want to handle. Run the sidecar on a machine with Python 3.9 or later that can reach Home Assistant and Ether.

For the first start, create a one-time code in Ether’s plugin drawer. From the unpacked directory, supply the code in `ETHER_PAIRING_CODE` and set `ETHER_URL` to your server’s address.

```sh
export ETHER_URL=https://ether.example
ETHER_PAIRING_CODE='your-one-time-code' python3 plugin.py
```

The SDK saves the tunnel credential. On later starts, keep `ETHER_URL` set and run `python3 plugin.py`. Set `ETHER_PLUGIN_STATE_DIR` to a private, persistent directory if the default location is temporary. An explicit `ETHER_PLUGIN_CREDENTIAL` takes precedence over the saved credential. The SDK uses the pairing code only when neither credential is available.

For development, run `python3 sdk/examples/home-assistant/plugin.py` from the repository root with the same environment. The checkout imports `sdk/python/ether_plugin.py`.

Keep both the tunnel credential and Home Assistant token private. Use TLS across untrusted networks.

Screenshots to add: plugin settings with playback mappings; Ask Ether approval card for a scene.

## Limits

Home Assistant must be reachable from the sidecar. Each event maps to one service and entity. Delivery is at least once; a service may run more than once after a retry. State results are capped at 100 entities. Home Assistant controls its own service permissions and availability. Ether does not ship a Home Assistant account or token.
