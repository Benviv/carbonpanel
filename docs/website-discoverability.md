# Website discoverability

The homepage and Stable docs are the public entry points. GitHub Pages renders
the docs as HTML and Cloudflare serves the canonical hostname. The public
robots file allows crawling, and the sitemap lists indexable canonical pages.
Immutable and Nightly docs stay readable. Where a page covers the same topic
as a Stable page, it points its canonical URL at Stable. Unique pages retain
their own canonical URLs.

[The agent-readable overview](https://carbonpanel.dev/llms.txt) links to the
installation guide, version selector, OpenAPI schema, image digests, releases,
registries, and source. The website marks the project and its publisher with
structured data. Search descriptions and social cards explain the relevant
content of each page.

After a Pages deployment, verify the homepage, docs homepage, a Stable guide,
a versioned guide, the sitemap, robots file, and agent overview through the
public Cloudflare hostname. Compare them with the GitHub Pages origin. Check
that duplicate guides canonicalize to an existing Stable URL and that the
sitemap contains only canonical pages. Submit changed public URLs to IndexNow
and use Search Console to inspect indexing and confirm sitemap retrieval.

Account and stateful demo routes are separate from the public documentation.
