---
type: Decision
title: Packwiz bakes that miss an entry
description: A server bake that could not install a required mod or datapack answers with an error that names it, and puts the version and loader back only if it changed no file.
status: stable
owners: [oss-runtime]
code_refs:
  - internal/packwiz/packwiz.go
  - internal/rpc/handlers/packwiz_ops.go
  - internal/rpc/handlers/node_content.go
sources:
  - title: Modpack Studio deployment modes
    resource: ../../docs/carbon-panel/src/content/docs/guides/modpack-studio.mdx
---
# Choice

A bake tries every server-side entry, also after one could not be installed.
If a required entry is missing at the end, the deploy answers with an error
that names what is missing, with the reason, and says what to do. The cause of
each failure and the whole list are in the panel log.

- If no file of the server was changed, the Minecraft version, mod loader and
  pinned build that the bake replaced are put back.
- If a file was written, or may have been, the server keeps the version and
  loader of the pack, because the installed files need them. The operator can
  deploy again: the bake writes every entry again.
- An entry marked optional does not make the bake fail. The success message
  names it.

An entry whose file is stored in the pack, as after an upload in Studio, is
installed from there and not downloaded. The file is found by its name in the
pack's folder for that kind, and is used only if it has the SHA-256 or SHA-512
of the entry. The URL does not decide: it is the panel's own, which the download
client refuses at a private address, and it is wrong once the address changes.

Both target directories are created before the first file is written, so a bake
that cannot create one has installed nothing under the old loader.

On a transport node, a client that leaves ends the bake: the entries that are
left count as missing, and the rules above apply. On a mapped node the bake
runs to its end.

# Rationale

A bake does not stage the pack first, so it cannot take back what it wrote.
Putting the old loader back under half of a new pack would be worse than an
incomplete pack on its own loader.
