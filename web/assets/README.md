# App icon

- `app-icon.svg` is the default color source (**1B · Correspondence**): a warm cream tile (`#F6EBD7`) with two fanned colored sheets (`#DB633F`, `#538F85`) tucked into a tilted deep-ink envelope (`#192F35`).
- `app-icon-monochrome.svg` is the monochrome line-art source (**M1a**): uniform-stroke outline artwork used specifically for clients that request monochrome icons (Android 13+ `<monochrome>` adaptive themed icon, Android notification status-bar icon `ic_stat_mail.xml`, and PWA `purpose: "monochrome"` icons / Web Push notification badge).

Run from the repository root to regenerate every web, PWA, Play Store, Android adaptive/monochrome/notification, and splash asset (requires `rsvg-convert` and Pillow):

```sh
uv run --no-project --with pillow python3 web/scripts/gen-icons.py
```

The `correspondence-1` query suffix in `manifest.webmanifest`, `app.html`, `+layout.svelte`, and `sw.js` busts cached icon URLs. Increment it whenever the artwork changes.
