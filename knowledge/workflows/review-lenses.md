---
type: Workflow
title: Review lenses
description: The recurring review questions to ask of your own diff before opening a pull request, where they live, and how to change them.
status: stable
owners: [oss-runtime]
code_refs:
  - REVIEW.md
  - internal
  - cmd
  - pkg
  - web/carbon-panel
  - docs
  - knowledge
  - scripts
sources:
  - title: Lenses for every change
    resource: ../../REVIEW.md
  - title: Lenses for the Go backend
    resource: ../../internal/REVIEW.md
  - title: Lenses for the console
    resource: ../../web/carbon-panel/REVIEW.md
---

# Steps

1. Finish the change and run its [checks](../testing/verification.md).
2. Open [REVIEW.md](../../REVIEW.md) and the area file it names for your paths:
   the [backend](../../internal/REVIEW.md) or the
   [console](../../web/carbon-panel/REVIEW.md).
3. Answer each lens with a file and line, or say why it does not apply. Fix the
   gaps, or name them in the pull request.

# Rules

- The questions live only in the `REVIEW.md` files. Do not copy them here: this
  concept is how a path lookup finds them.
- They are kept outside `knowledge/` because review tools look for that file
  name beside the code, and one set of questions should serve the author and the
  reviewer. Splitting them into concepts was rejected: it would need several
  linked files under the 60-line limit, and review tools would not read them.
- Add a lens when the same kind of finding has come up in at least three review
  threads. State how many, and cite two or three pull requests by number. Do not
  describe an unfixed defect.
- Prefer a mechanical check to a lens. When a check covers a lens completely,
  delete the lens.
