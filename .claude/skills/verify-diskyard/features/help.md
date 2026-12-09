# Help

The documentation in `docs/` is part of the page: `ui/help.ts` turns each `docs/*.md` into HTML when the UI is built, so it matches the running version and works with no internet. A change to `docs/` needs `make ui`, like a change to `ui/`.

## Sub-features

- `help-index` Help lists every page in `docs/` with its sections.
- `help-page` a page shows its steps, tables and examples, with "On this page" beside it where there is room.
- `help-links` a link between pages opens the other page at the heading it names, and Back returns.
- `help-from-empty` an empty Backups or Alerts section links to the page that says how to set it up.
- `help-phone` on a phone, Help is in More, and tables stack instead of scrolling sideways.

## How to get to it (user POV)

- `Help` at the bottom of the sidebar; on a phone, `More` then `Help`.
- `Go to` (Ctrl K) finds `Help` and each page by its title or a section's name.
- The address is `#/help`, `#/help/backups`, `#/help/backups/running-backups`.

## Driving it with verify

Preconditions:

- The demo (`verify launch demo`); Help needs no data.

- **List and page.** Run `verify browser --run help 'click=button|Open the demo' 'click=button|Help' 'see=These pages come with diskyard' look=index 'click=link|Alerts and monitoring' 'see=Send them to ntfy' look=page shot=page`. The screenshot shows numbered steps with code blocks and the "On this page" list.
- **Links.** Continue with `'click=link|Notifications on your phone' 'see=Installing diskyard' back 'see=Send them to ntfy'`.
- **From an empty section.** Run `verify browser --run help-from-empty 'click=button|Open the demo' 'click=button|Alerts' 'click=link|Help has an example.' 'see=Send them to ntfy'`.
- **Phone.** Run `verify browser --phone --run help-phone 'click=button|Open the demo' 'click=button|More' 'click=button|Help' 'click=link|Scripts and AI assistants' 'see=MCP over SSH' look=page shot=page`. The table at the top is three stacked blocks, and nothing runs off the side.

## Gotchas

- The build fails, by design, when a doc links to a page or heading that does not exist, contains raw HTML, or has a link `ui/help.ts` cannot place. The message names the file.
- A heading's address is GitHub's anchor for it. Renaming a heading breaks links to it from other pages (caught by the build) and from the UI's empty sections (`Backups.svelte`, `Alerts.svelte`; caught by the `help-from-empty` run).
- `click=link|Help` is the way back on a page; `click=button|Help` is the sidebar entry.
- The share editor mentions Help in words only: a link would leave a dialog that may hold unsaved changes.
