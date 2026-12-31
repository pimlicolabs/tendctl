# tendctl.dev

Vercel uses `site/` as its project root. From this directory, build and serve
the landing page, documentation and benchmark viewer together.

```sh
npm ci --prefix docs
npm run build --prefix docs
node build.mjs
node --test site.test.mjs
python3 -m http.server -d dist 8000
```

The Docker build runs the same steps and serves the result with Caddy.

## Search and link previews

`robots.txt` points to the root sitemap. The build includes each directory
with an `index.html` in the assembled site. Starlight also builds its own
docs sitemap. Keep `llms.txt` short and link to the relevant guides when
adding a new way to use tend.

The homepage and viewer use their own titles, descriptions and canonical
URLs for link previews. They share `social.png` (1200 × 630) with the docs.

## Benchmarks

The [benchmark repository](https://github.com/pimlicolabs/tend-benchmarks)
owns the cases, results and viewer. It publishes a four-file archive for each
site release. The build inserts the homepage header and footer into the
viewer's `<!-- site header -->` and `<!-- site footer -->` slots. Links to
homepage sections still point to the homepage from `/benchmarks/`.

`benchmarks.json` pins the release tag and SHA-256. A `null` pin omits the
viewer and its links. A failed download or checksum stops the build.

The **Update benchmark site** workflow checks daily for a new public archive.
Run `gh workflow run update-benchmarks.yml --ref main` to check immediately.
Enable **Allow GitHub Actions to create and approve pull requests** in
tendctl's Actions settings for the bot to open a PR. It only proposes the pin.
Review the release and check `/benchmarks/` in the Vercel preview before
merging. Revert the pin PR to roll back.

To preview an unpublished archive locally, run the following from a full
benchmark checkout with tend's tags available.

```sh
./bench tools install --tool ansible  # once, for current playbook counts
./bench site --release
tar -czf /tmp/benchmarks.tar.gz -C web/dist index.html app.js style.css data.json
```

Back in `tendctl/site`, after building the docs, run
`node build.mjs /tmp/benchmarks.tar.gz` and serve `dist/` as above.
The explicit local archive bypasses the release download and pin check.
