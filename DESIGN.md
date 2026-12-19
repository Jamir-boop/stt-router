# Design System: stt-router dashboard

The dashboard adopts the Palatine Labs Control Room system. The source of truth is the Palatine
design system and its token layer; the page inlines those tokens.
This file records only how stt-router applies it.

- Tokens: the Palatine grey ramp (`--d1..--d8` / `--l1..--l8`), semantic `--bg --panel --raise --inset --border
  --line-2 --text --ink-2 --muted`, gold `--accent/--accent-ink/--accent-fill` for the one primary action,
  attention and focus only, red for failed/offline/invalid only, no green. Dark by default (`color-scheme: dark`).
- Layout: the Canvas. A sidebar on the ground (`--bg`), one raised `main` (`--panel`, 1px `--border`, 12px radius,
  8px clear of the window); sections inside joined by hairlines, not boxed. Page head over a double rule.
- Status is shape plus word: hollow square ready, gold cooling (with time), red invalid/failed, grey square disabled.
- Type: Inter 13px body, 11px floor, uppercase 11px/.1em labels; monospace only for model ids, keys, versions.
  Inter is self-hosted (vendored woff2, served by the binary).
- One float shadow for menus, popovers and dialogs only.
- Selection and the current page: a 2px `--text` bar on the grey wash, never gold.
