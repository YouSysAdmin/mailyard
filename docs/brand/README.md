# Mailyard brand

The mark is a bounded plot with a gate broken into its top edge, holding
a letter, drawn on a 32 unit grid. The wordmark is "Mailyard" in Geist
SemiBold (600), the console typeface, set as outlines so no font is
needed to show it.

| File                                 | What                                                  |
| ------------------------------------ | ----------------------------------------------------- |
| `mailyard-mark-on-light.svg`, `.png` | The mark, dark ink `#0a0a0a`, for light backgrounds   |
| `mailyard-mark-on-dark.svg`, `.png`  | The mark, light ink `#fafafa`, for dark backgrounds   |
| `mailyard-logo-on-light.svg`, `.png` | Mark and wordmark side by side, for light backgrounds |
| `mailyard-logo-on-dark.svg`, `.png`  | Mark and wordmark side by side, for dark backgrounds  |
| `mailyard-mark-color.svg`, `.png`    | The mark in colour, for any background                |
| `mailyard-logo-color.svg`, `.png`    | Mark and wordmark in colour, for any background       |

The colour versions stroke the mark with a cyan `#0891b2`, indigo
`#6366f1`, violet `#8b5cf6` gradient, and the wordmark takes the same
gradient. Every stop keeps at least 3.6:1 against both white and
GitHub's dark `#0d1117`, so one file serves both themes. The plot is
open at the gate, so the colour is in the stroke rather than a filled
tile.

The PNG files have a transparent background: the marks are 1024x1024, the
logos 512 high. Use the SVGs wherever they are accepted.

The name is written Mailyard in prose and titles, lowercase only for
the commands, binaries and paths: `mailyard`.

The console draws the same mark from `web/src/assets/brand-mark.svg`
in the theme's colours, and its sign-in pages show
`web/src/assets/brand-logo-color.svg`, a copy of
`mailyard-logo-color.svg`. The docs draw theirs from
`docs/themes/mailyard/static/assets/logo/`.
