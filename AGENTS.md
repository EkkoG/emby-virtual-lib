# emby-virtual-lib Development Guide

## Architecture & Scope
- Go reverse proxy sitting in front of Emby Server to expose virtual libraries, Emby 4.10 server-driven home sections (`HomeSections`), and per-user views.
- Keep this repository 100% generic and public-safe: never hardcode private server IPs, domains, user names, or API keys.

## Emby 4.10 Reverse Proxy Gotchas
- **Server-Driven HomeSections & Synthetic Section IDs**:
  - `hookSectionLatestRe` matches `/Users/{uid}/Sections/latestmedia_<id>(_mobile)?/Items$`.
  - In `proxy.go` `modifyResponse`, allow upstream HTTP `400` alongside `500` on synthetic section routes because Emby 4.10 may reject non-numeric synthetic section IDs with `400` before the proxy replaces the response.
  - Do **not** truncate `smalllibrarytiles` (`userviews`) by `Limit`; preserve full native library tile lists.
- **Mobile Spotlight Portrait Poster Adaptation (`mobile_spotlight_image: Primary`)**:
  - Emby 4.10's `hometab.js` sends `displayMode=mobile,desktop` for **both** desktop and phone clients (only TV sends `displayMode=tv`), and `apiclient.js` omits `displayMode` on subsequent `/Sections/{sectionId}/Items` requests.
  - Therefore, client classification **must** use `HomeSections` as the single source of truth and encode the result into the synthetic section ID suffix (`_mobile`). Never fall back to re-classifying the client inside `hookSectionLatest`, or unified TV apps (`Emby for Android` in TV mode) will lose 16:9 backdrops.
  - In `isMobilePortraitRequest`, always run explicit `tv`/`desktop` `displayMode` rejections and tablet/TV/desktop device exclusions (iPad, Galaxy Tab `SM-T`/`SM-X`, MatePad, Mi Pad, Macintosh, Android TV, Apple TV, Chromecast, Google TV, etc.) **before** accepting `displayMode=mobile`, `Sec-CH-UA-Mobile: ?1`, phone UAs, or `Emby for iOS`/`Emby for Android`.
  - Emby 4.10 spotlight image fallback order is `BackdropImageTags` > `ParentBackdropImageTags` > `ImageTags.Thumb` > `ParentThumbImageTag` > `ImageTags.Primary` (with `ImageTags.Logo` overlaid).
  - When fetching upstream items for `_mobile` spotlight, ensure `Primary` is included in non-empty `EnableImageTypes` and `PrimaryImageAspectRatio` is included in `Fields`. Only strip horizontal backdrop/thumb fields when the item actually has a portrait Primary poster (`PrimaryImageAspectRatio` absent or `< 1.2`, or Episode with `SeriesPrimaryImageTag`/`ParentPrimaryImageTag`), always preserving `Logo`.
  - When parsing `X-Emby-Authorization`, slice the lowercased string directly (UTF-8 multi-byte safe) and URL-unescape extracted values.
- **Reverse Proxy Routing Docs**: Keep Nginx regex examples in both `README.md` and `README-en.md` in sync whenever synthetic section ID patterns change.

## Build, Test & Release Workflow
1. Run full race-enabled Go unit tests before every commit:
   ```bash
   go test -v -race ./...
   ```
2. Cover config validation, client classification matrix (phone vs tablet vs desktop vs unified TV app), upstream HTTP `400` handling, query parameter injection, and Movie/Episode image rewrite in `main_test.go`.
3. Push to `main` so GitHub Actions builds, publishes, and signs the container image on GHCR; never rely on ad-hoc unverified binaries.
4. After deployment, verify all four client profiles end-to-end against live `HomeSections` + `/Sections/{id}/Items`: iPhone (`_mobile`, portrait `Primary` + `Logo`, zero `Backdrop`/`Thumb`), iPad (16:9 `Backdrop`), Desktop Web (16:9 `Backdrop`), and unified `Emby for Android` in TV mode (16:9 `Backdrop`).
