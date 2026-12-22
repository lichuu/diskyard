# Diskyard console design

The person using this owns a NAS and knows what SMB, NFS, a pool and a
parity disk are. Every screen should make them think "oh, this is easy". If a
screen needs a paragraph to explain itself, the screen is wrong.

The reference for a list is the Jobs tab, `src/views/Protection.svelte`, with
`src/rows.css`. The reference for cards and forms is the Folders tab,
`src/components/PlacementFolders.svelte`, with `MoreMenu.svelte`,
`StoragePlanModal.svelte` and the "Shared patterns" block at the end of
`src/app.css`. Copy their shapes; do not invent new ones.

## Rules

1. **One thing, one row.** Things you manage (shares, users, pools, disks,
   jobs) are a `ul.rows` of `li.row`: one panel, a line per thing, its facts
   and forms opening under the line. Cards (`ul.cards-grid` of `li.card`) are
   for a few things that need a picture or an address to tell apart: folder
   rules, snapshots, cloud storage, alert destinations, API keys. Tables are
   only for run history and files.
2. **One main button per thing.** On a card it is the action that state is
   for, as `.btn.primary`. In a row it is a quiet `.btn.sm`, and `.primary`
   only when the thing needs attention ("Resume", "See what went wrong").
   Everything else goes in the menu, one label per entry and nothing under
   it. No row of five buttons.
3. **A picture before words.** Show state with a pill (`.badge.state` +
   `.on` a green dot, `.hold` amber, `.broken` red), always with its word, so
   that problems stand out and good news stays quiet. Show fullness with a `.meter`, and
   relationships with boxes (`.well`) and an arrow. Numbers carry units.
4. **No helper text.** No taglines, subtitles, intros, hints under fields,
   options or menu entries, captions that repeat the value, or sentences that
   explain the app. Live facts, errors and the consequence in a confirm stay.
   If a screen needs the words to make sense, fix the layout: a better name,
   grouping, order, a better control, a default, a unit in the field. Never
   move the words into a tooltip, "?" or expander.
5. **Standard terms, plainly.** Admin, Viewer, Read, Read and write, SMB,
   NFS, parity, scrub. No baby words and no paraphrase of a term the reader
   already knows. Fast and slow storage for the two places of a folder rule.
6. **Details on demand.** Commands, device names, IDs and logs sit in the
   opened row, or behind a `<details class="reveal">` whose summary says what
   it shows ("Show the 5 steps"). They are never the first thing on screen.
7. **Red means data is erased.** `.danger` styling and a typed confirmation
   phrase are only for actions that destroy data. Everything else is one
   clear button whose label is the verb ("Move files", "Scrub", "Go ahead").
8. **Choices are cards.** Two to four options are radio `.choice` cards in a
   `.choices` grid with the common one preselected, not a `<select>`; the
   option's name says it all, with no line under it. A yes or
   no is a `.tick`. More than four options is a flow, not a wall: ask one
   question at a time in a dialog, three or so answers each, where picking an
   answer moves on and Back returns (see New job on the Protection screen).
9. **Forms ask only what is needed.** Group fields into `.well`-like boxes
   that mirror the card they produce. Put Browse next to the field
   (`.with-browse`). Advanced fields go behind a reveal. A typed value never
   needs an extra "Add" click to count.
10. **Errors tell the person what to do.** Show the server's message as it
    is, in a `.notice.bad`, next to what caused it.
11. **Works on a phone.** Cards stack, menus fit the screen, nothing scrolls
    sideways at 390px.
12. **Empty is one line.** An empty list says so in one short line, with the
    button that creates the first thing next to it.

## Do not

- Do not add uppercase eyebrow labels, decorative icons, gradients, shadows
  beyond the menu's, or animation.
- Do not change what the server is asked to do. This is a change of
  presentation: every action that exists today stays reachable.
- Do not load fonts or anything else from the network. The console must work
  on a LAN with no internet.
