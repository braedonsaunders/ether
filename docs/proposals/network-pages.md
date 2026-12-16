# Network pages

Keep the collection tile and let it open a shared Recommendations template with one input, **the item you opened**. Start with the existing Vela collection page, which already generates “Trending on {name}” (internal/personalize/collection_page.go:109–118,155–165). Add New shows and Classics from independent index reads, then let owners edit the shared list or replace it for one tile. Defer New movies until Ether knows which movies belong. Keep the flat collection available everywhere. A page should reuse the designer without promising that every Home row or every app can use it.

## What exists

References use ed18a0c14e unless marked Sort (origin/queue/042-collection-sort, 4ea51b8ef0) or Art (origin/queue/042-network-wordmarks, c61c677c36). Client conclusions describe server contracts. Actual app navigation still needs device verification.

- **Rows & Pages.** The redesign moved Home policies, collection placements and discovery sources into Recommendations (internal/personalize/migrate_rows_pages.go:13–20). Page keys cover Home and library tabs. Pages store ordered rows, viewer variants and revisions. Rows carry a source and parameters, look, placement and library scope, including an option to repeat per library (internal/core/pages.go:19–51,57–81,102–136,161–169). Starter lists mix activity, recommendations and discovery. Networks and selected or prefix-matched Collections are distinct Home card sources (internal/personalize/page_template.go:18–43, internal/personalize/sources.go:136–147).
- **Opening cards.** A Home Collections row can embed 1–50 rows with IDs, names and sources. Recent uses release or added date and days, Top rated uses rating and votes, Genre takes a genre, and Popular sorts by popularity. Media can select a type, library or plugin kind (internal/core/pages.go:115–127, internal/personalize/collection_page.go:27–45,57–93,285–325). The drawer offers grid or page and edits the nested list (web/src/pages/recommendations/RowDrawer.tsx:2142–2180). Networks bypass that editor's saved layout through a synthetic single-row definition (internal/personalize/collection_page.go:62–64,105–120).
- **Membership matters.** Networks use a key hashed from the lowercased name, aliases and a show collection header (internal/collections/home_networks.go:50–78). The app selects allowed show libraries and skips plugin libraries. The index joins studio metadata to non-adult shows (internal/app/build_personalization.go:295–317, internal/networkindex/members.go:5–7,16–29). This establishes a catalogue association, not current streaming rights. Matching a movie studio name alone would be misleading.
- **The flat list has a ceiling.** It pages through up to 200 popularity candidates. Sort reranks that window using popularity, votes and release or last air date (internal/collections/home_networks.go:14,135–161, Sort internal/collections/home_networks.go:18,167–214). A new or older show outside those 200 cannot appear by rearranging them.

## Recommended design

### One template, one binding

Add a scoped template alongside Home and library pages. Reuse the ordered Row list, source validation, names, look, audience, schedule and revision handling. Keep RowScope for libraries. Give the template a typed input such as network, studio, genre, collection, person or plugin catalogue. The server binds an opaque entity ID at open time. A display token such as “{name}” affects text only.

Store one optional default per kind and sparse replacements keyed by kind and entity ID. Use a separate validated template key namespace in the page store so a template cannot accidentally become Home or a library tab. Initially allow fixed title rows only, with no nested cards, automatic picks or per-library expansion. Adapt existing CollectionPageLayout rows into this representation on read, preserving their IDs and order. Leave existing grid choices intact. No data rewrite for the first release.

1. Vela sends the collection ID and originating Home row ID to the existing page route (internal/frontends/vela/frontend.go:1260, internal/frontends/vela/collection_cards.go:81–98). Preserve both in navigation. For a direct collection link without row context, use the grid.
2. Resolve the effective viewer row and check activity, card membership and visibility again. Use the existing checks as the baseline (internal/personalize/collection_page.go:95–143, internal/collections/card_headers.go:72–80, internal/experience/collection_layout.go:23–39). A template never grants access. Reject inaccessible cards even if a replacement exists.
3. Choose the entity replacement, then an explicit origin layout, then the kind default, then the built-in template. Only opt existing Collections rows into this path when they have a layout. Resolve network aliases from server configuration. A renamed network may get a new key, so flag unmatched replacements for reassignment.
4. Intersect entity membership, allowed libraries, viewer policy and row filters before ranking results. Return one neutral collection header, ordered Home rows and the flat destination from Experience. Preview and client adapters consume the same result. Keep flat ordering independent of page edits.

### Defaults and owner controls

For HBO Max, show **Trending on HBO Max** using Sort's activity ranking, **New shows on HBO Max** by premiere date in the last 90 days, and **Classics on HBO Max** by premiere date at least 20 years ago, newest qualifying first. Exclude unknown and future dates from dated rows. Give specific rows first choice on duplicates, refill Trending within its budget, and drop empty rows. If the visible card yields no useful rows, offer the grid. Add **New movies** with the same 90-day rule only for sources with explicit movie membership and an indexed movie path.

In Recommendations, “Edit page” opens one ordered list with a sample tile and viewer preview. The destination picker starts at “All networks”. Selecting HBO Max shows the inherited list. “Customize HBO Max” saves a copy on first edit. Explain that later default edits skip this copy. “Use shared page” deletes it. Offer add, rename, move and remove, with only supported filters. Show “Shared” or “Custom” from the saved data. No enable switch, separate network settings or pre-created pages.

### Delivery by client

| Client | What opens and what to ship |
|---|---|
| Vela | Return the existing header, finished Home-shaped rows and See All link (internal/frontends/vela/collection_cards.go:143–174). Verify that supported builds request the page with the row ID. Older builds can open items. Keep Art's queued artwork and wordmark/color fields (Art internal/personalize/collection_cards.go:107–112, internal/frontends/vela/collection_cards.go:144–152). Plugin screens use negotiated document renderers and viewer data streams (internal/frontends/vela/plugin_screens.go:14–19,33–41, internal/screens/types.go:1–4). This page needs no plugin document. |
| Plex | A Home shelf contains collection directories pointing at /library/collections/{key}/children (internal/frontends/plex/collection_card_hubs.go:18–39, internal/frontends/plex/handlers_hubs.go:2990–3003). Keep the flat children grid. Section hubs are a separate request path (internal/frontends/plex/home_sections.go:467,1276). No basis here to promise that apps will request or draw hubs inside a collection. A future explicit Home placement could expose a scoped row as a normal hub. |
| Jellyfin and Emby | Recommendations can become personal folders. Network shelves are tagged for TV. BoxSets open through parent-based item queries (internal/frontends/mediabrowser/personal_home.go:562–596, internal/frontends/mediabrowser/jellyfin_browse.go:637–658, internal/frontends/mediabrowser/browse.go:1799–1815). Keep the flat list. A folder of subfolders would add another click and require separate app validation. |
| Silo | Collection sections carry cards, while collection opens return items and paging (internal/frontends/silo/collection_rows.go:31–85, internal/frontends/silo/collections.go:455–496,579). Keep that response. Add sections only with an agreed client capability and navigation change. |

**See All needs an explicit decision.** Sort separates the sortable list from authored rows and tracks sort with the cursor. Its indexed smart-collection path excludes networks (Sort docs/protocols/vela-collection-sort.md:22–31, internal/collections/sorted_page.go:17–20). Preserve that link and sorting. Label the current destination “Browse popular shows” in capable clients until complete membership paging exists. A dated row can contain titles outside this list. For full browsing, add a separate keyset order over the membership index with a stable title-key tie break. Never imply every sort covers the full catalogue.

### Cost and correctness

Do not copy the full layout read into the new path. It requests up to 5,000 members and hydrates in batches of 200 before building rows (internal/collections/engine.go:29, internal/collections/card_headers.go:499–502, internal/experience/collection_layout.go:40–72). Network reads already take a smaller path (internal/collections/card_headers.go:260–261).

- **Cheap with bounded seeks.** Reuse the popularity window for Trending or Popular. Seek the release index backwards within separate date ranges for New and Classics. Merge across aliases and library buckets by date and key, deduplicate and hydrate only winners. The schema also indexes score, which stores rating (internal/networkindex/schema.go:15–26, internal/networkindex/members.go:5). Rating order alone is feasible. Vote thresholds, genre intersections and added-date ordering each need proof of bounded work before enabling.
- **Require an explicit source capability.** A studio or genre needs a matching ordered membership index, a person needs indexed credits, a saved collection needs its effective membership and order, and a plugin needs a locally indexed catalogue partition. Keep unsupported combinations out of the picker. Do not filter global Top 10, Because you watched, Continue Watching or Watchlist after taking their first page. Defer them until their producers can intersect membership cheaply. Never call a plugin, provider or model during an open.
- **Bound work, including rejections.** Today's query can walk past rejected titles to satisfy LIMIT (internal/catalog/home_networks.go:450–470,496–517). Start with six rows of 20, 64 bucket seeks and 1,200 examined index entries total per page, including visibility probes. Allocate across rows and aliases. Cap raw ordered key reads before expensive checks, evaluate full policy on those keys, then rank eligible titles. Return fewer results on exhaustion. Never fall back to a scan. Batch title and artwork reads, reuse request-local results and cancel at one second or the caller's earlier deadline. Plex metadata allows 15 seconds including rendering (internal/frontends/plex/metadata_deadline.go:12–23).
- **Release gates.** Check SQLite and PostgreSQL plans and visited entries with small and large libraries, sparse permissions, overlapping aliases, cold caches and all candidates denied. Require constant work ceilings, no catalogue-wide sort, no leaks and a proposed p95 below 300 ms. Verify page, grid, cursor, branding and back navigation per app before claiming support. These are targets, not measurements.

## Alternatives

| Approach | Owner effort | Viewer value and reach | Size and risk | Performance | UI fit |
|---|---|---|---|---|---|
| Scoped designer templates | None initially, edit once or override | Full Vela page, flat elsewhere | Medium, shared validation and storage | Bounded per supported source | Same Recommendations list |
| Virtual library per network | Manage section visibility and pins | Potential Plex section hubs and MediaBrowser views, no guaranteed tile handoff | Large, new IDs, navigation and compatibility work | Multiplies section discovery and hub requests | Crowds library navigation |
| Auto rows in collection layouts only | None, limited customization | Immediate Vela gain, flat elsewhere | Small, best first step | Independent seeks required for complete date ranges | Existing drawer, limited reuse |
| Place scoped rows directly on Home | Choose each promoted network | More clients can see a shelf, no richer tile open | Small to medium, placement rules | Adds cost to every Home load | Familiar but crowds Home |

## Phases

Estimates are engineering days including focused verification. Paths below are relative to internal/ unless stated otherwise.

1. **Useful defaults, 3–5 days.** Add bounded release windows and shared work limits, keep Trending, ship two dated rows without storage changes. Touch catalog/home_networks.go, collections/home_networks.go, experience/collection_layout.go, personalize/collection_page.go and frontends/vela/collection_cards.go. Check the Vela tap and list label before rollout.
2. **Shared editing, 5–8 days.** Add typed templates, replacements, source eligibility and matching preview. Touch core/pages.go, personalize/{pages,pages_api,collection_page,preview}.go, web/src/lib/recommendations.ts and web/src/pages/recommendations/{Recommendations,RowDrawer}.tsx at repo root. Verify saved grids and viewer variants survive.
3. **Complete browsing, 4–7 days.** Add indexed membership paging and cursor validation in catalog/home_networks.go, collections/home_networks.go, experience/collection_sort.go and frontends/vela/collection_cards.go. Preserve Sort's existing orders and check flat clients for regressions.
4. **Expand by evidence, 3–6 days per indexed source.** Start with saved collections in collections/card_headers.go and personalize/collection_page.go. Evaluate studio, genre, people and plugin catalogues separately. Movie membership needs a separate estimate for data sourcing, networkindex/{members,schema}.go, app/build_personalization.go, backfill and mixed-media client behavior.

## Owner decisions

1. **What counts as a network movie?** Require explicit catalogue membership. Leave the row absent until then.
2. **What does New mean?** Premiere or release within 90 days. Reserve “Recently added” for an indexed added date.
3. **Should overrides follow shared edits?** No. Keep an independent copy with one reset action.
4. **Should flat clients get extra libraries?** No. Consider explicit Home placement only after demand is clear.
5. **Can dated rows launch before full browsing?** Yes, if the client labels the limited list accurately. Otherwise ship complete browsing first.
