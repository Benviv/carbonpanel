<!-- SPDX-License-Identifier: MPL-2.0 -->
# Homepage artwork

The homepage hero and closing horizon use four community-built Minecraft world
renders stored under `landing/assets/worlds/` in both 2560px (`<slug>.webp`)
and 1280px (`<slug>-1280.webp`) responsive WebP formats:

- `cherry-plaza.webp` — *Cherry Plaza* by Dancsa222 (default hero scene and
  backdrop for the regenerated Open Graph and repository social cards)
- `kingdom-keep.webp` — *Kingdom Keep* by Druss
- `tuscany-villas.webp` — *Tuscany Hills* by Zynnphony (also serves as the
  full-bleed closing call-to-action horizon)
- `mistral-lagoon.webp` — *Mistral Bay* by Juiceswl

Each community render is licensed under CC BY-SA 4.0 and credited on-page via
the hero credit trigger and attribution dialog, as well as in `NOTICE.md`.

Mod loader icons in `landing/assets/loaders/` provide vector marks for Vanilla,
Paper, Fabric, Forge, NeoForge, and Purpur alongside the compatibility strip.

The marketing fonts are IBM Plex Sans and IBM Plex Mono, Latin WOFF2 subsets
from Google's font distribution. Their SIL Open Font Licences are in
`landing/assets/fonts/`. Panel fragments use the existing vendored Inter and
JetBrains Mono files with their original attribution.

## Responsive tint

At stacked widths, a copy-sized tint combines with the full-bleed scrim.
Keep the text contrast consistent across all four scenes and feather the
copy tint gradually into the visible artwork at tablet widths.

## Social cards and README banner

`landing/assets/og.png` (1200 × 630), the dedicated documentation/design-system
cards (`landing/assets/og-*.png`), and `assets/branding/social-preview.png`
(1280 × 640) are rendered from `assets/branding/social-preview.html` via
`scripts/generate_social_cards.py` using `landing/assets/worlds/cherry-plaza.webp`,
the approved brand lockup, and local IBM Plex fonts. `assets/readme/hero.png`
is rendered at 1200 × 440 from `assets/readme/hero.html`.

## Archived generated terrain studies

The earlier built-in ImageGen concept renders (`landing/assets/graphite-terrain.webp`
and `landing/assets/graphite-world.webp`, created on 12 November 2026) remain
archived on disk for reference only and are no longer displayed on the homepage
or embedded in generated social cards.
