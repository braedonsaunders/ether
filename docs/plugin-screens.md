# Plugin screen navigation

A plugin with the `screens` capability can contribute document-backed screens
under `ether.contributes.screens`. A navigation screen opens the document at
`pages.index`. Omit `placement` to use the default `navigation`, or set it to
`hidden` to make the screen reachable only through a navigate action.

To use a library's navigation slot in Vela, set `libraryKind` to the key of one
of the same plugin's `ether.contributes.mediaKinds`. Each kind can be bound to
one screen, and that screen must use navigation placement. For example, a plugin
that declares the `game` kind can contribute:

```json
{
  "id": "games",
  "title": "Games",
  "placement": "navigation",
  "libraryKind": "game",
  "pages": {"index": "screens/games.json"}
}
```

When the kind has an active library that is published to Vela and visible to the
viewer, the screen entry in Vela bootstrap has a `library` property such as
`"library": "42"`. The value is the same decimal string as the library's `id`
in `GET /vela/v0/libraries`. Vela opens the screen from the library's navigation
slot, using the viewer's existing order and hidden state. The library remains
published for browsing, title pages, search and launches.

If the library is missing, unpublished or inaccessible to the viewer, Ether
omits `library` and the screen remains a standalone navigation entry.

## Viewer-scoped history

A hosted plugin can use a `from: "plugin", scope: "viewer"` source to
show the current viewer's activity from that plugin. Declare
`ether.permissions.viewers.watch_history: "own_items"` and call
`ether.viewers.history(viewerId, limit, offset)`, using the authenticated
`X-Ether-Viewer` header on the screen source request. This revocable
permission requires no list of viewer grants. The call returns an array
whose entries have `id` (the kind's external item ID), `kind`, `level`, and
`watchedAt` (an RFC 3339 timestamp). Return a `$item` envelope using that
`kind` and `id` to project a viewer-authorized title card.

Each visible item appears once, ordered by the most recent player launch,
watch position or committed automatic resume checkpoint. Continue playing
uses the same order for client-launch titles. Loading a ticket for prefetch
and staging a checkpoint do not record activity. Client-launch activity is
only exposed through this scoped plugin history and Continue playing. It
does not write media watch positions, watched flags, or scrobble events.
Other watch-history permission levels and their response shape are unchanged.
