# Optional NZBGet descriptor handoff

Ether can delegate the NZB grab for selected Prowlarr imports to a separately
installed NZBGet 26+. Ether still searches, ranks releases, validates and vaults
the NZB, and plays media with its own NNTP engine. NZBGet queues a paused URL
job and the SCAN extension copies only the descriptor. No provider, indexer,
credentials, or media files are supplied.

1. Copy this directory into NZBGet's ScriptDir as `EtherDescriptor`, with
   `capture.sh` executable. Add the category `ether-descriptor` and enable
   this extension for that category. Keep jobs in the category paused.
2. Share a private writable handoff directory between the two processes,
   at `/handoff` in the NZBGet container or at the path specified by its
   `ETHER_NZBGET_HANDOFF_DIR` environment variable. Use the same non-root UID
   for both processes, or explicitly arrange compatible access to the
   handoff directory and files. Only Ether and NZBGet should have access.
3. Set these environment variables for Ether and restart it.

   | Variable | Value |
   | --- | --- |
   | `ETHER_NZBGET_RPC_URL` | Owner-configured NZBGet HTTP(S) URL ending in `/jsonrpc` |
   | `ETHER_NZBGET_HANDOFF_DIR` | Absolute shared directory path as seen by Ether |
   | `ETHER_NZBGET_USERNAME` | NZBGet RPC user, when authentication is required |
   | `ETHER_NZBGET_PASSWORD_FILE` | Path to a private password file, when required |

4. For example, on a private Docker network with a service named nzbget,
   set the RPC URL to the service origin followed by `/jsonrpc` and use
   `ETHER_NZBGET_HANDOFF_DIR=/handoff`. Mount the shared folder on both
   services and supply the RPC password using a mounted secret file.
5. Under Sources → Indexers, edit an imported Usenet indexer and enable
   **Fetch NZB files through NZBGet**. Save. The switch defaults to off.
   Setting the RPC URL alone does not change any grab. Switch it off again
   to restore native grabs before removing the server configuration.

Only native Prowlarr imports with a download link on their configured origin
and matching /<indexer-id>/download path are supported. GUID-only and external
links fail closed. The URL can contain a Prowlarr API key. Use a trusted,
isolated NZBGet instance with protected RPC, logs and history. Treat the
handoff as a transfer of those credentials. A foreground probe may trigger
acquisition before final playback selection. A selected indexer never falls back to an Ether grab after an
NZBGet error. Background work may reuse vaulted NZBs. It does not submit
new delegated grabs. Ether uses its normal grab budget and concurrent request
deduplication before delegating.

NZBGet owns its HTTP redirects and egress. Configure its allowed destinations
and VPN policy for the workflow your indexer supports, including streaming.
Only the owner-configured initial Newznab origin is handed to NZBGet. For a
dedicated fetcher, restrict its access to NNTP. On a shared NZBGet instance,
use the dedicated category and leave the normal download categories alone.
Ether requests removal of its own job after handoff or timeout. If the RPC
connection is down during cleanup, the job is still paused and can be
inspected in NZBGet.
