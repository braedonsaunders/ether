# Unreleased

## Playback

- Activity › History opens again on servers that were upgraded from v0.4.1 to a v0.4.2 beta on SQLite, instead of failing with "History unavailable"; opening History no longer writes to the database, and one unreadable row no longer fails the whole page, thanks to @roadhazard for the report and @thewikki for finding the cause (#1525, #1531).
- Usenet playback reads ahead further and in parallel, sized to how fast articles actually arrive, so fast connections keep the picture fed and a single slow article no longer holds up the rest.
- When a local drive is unplugged or offline, playback says so plainly, History shows the drive outage as the reason, and the drive is checked again as soon as someone presses Play.
- History keeps every failed play with the real reason, including starts that stalled before the first picture, and no longer mixes failed attempts in with viewings that actually started.
- Infuse gets the quality and source it asks for, and a source that failed to start on a device is avoided on that device's next automatic pick.

## Downloads

- Ether keeps a record of every title it holds for you, and background downloads give way to playback, so a download running at the same time does not hold up pressing Play, thanks to @natedoggio (#1508).
- Arr downloads check pack files in parallel, can be retried after a failed import, and say when an NZB is missing too many pieces to repair. Current grab failures show in the console as dated warnings.

## Search

- Searching for a person's IMDb or TMDB id or link finds their films and shows, and TVDB and anime database ids and links find the matching title (#1513).

## Plex

- Season lists open quickly, with the right episode counts, on shows nobody has opened yet.

## Jellyfin and Emby

- Scrolling deep into very large TV libraries pages quickly in every sort, and sorting episodes by Date Played no longer takes tens of seconds per page on SQLite.
- Pages for people from plugin libraries list their titles, and episode lists filtered by those people answer at once, thanks to @EsmailELBoBDev2 (#1517).

## Vela

- Choosing a sort without a direction uses that sort's natural order: titles A to Z, and newest, highest rated and most popular first, thanks to @EsmailELBoBDev2 (#1526).

## DLNA

- TVs and players that ask for a sort order when browsing now see their folders instead of an empty list, thanks to @EsmailELBoBDev2 (#1524).

## Server

- Show episode counts stay exact for viewers with content restrictions, even after what they are allowed to see changes.
- Ratings lookups stay within each provider's real daily limit, wait until the date the provider gives before trying again, and say in Maintenance whether a key was rejected, a daily limit was reached or a provider was briefly unavailable (#1304).
- Posters and other artwork are no longer held up while the server is busy writing the catalogue, thanks to @EsmailELBoBDev2 (#1518).
