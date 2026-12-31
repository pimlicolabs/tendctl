// Run on the assembled site so the tests cover the actual pinned archive.
import assert from 'node:assert/strict'
import { existsSync, readFileSync } from 'node:fs'
import test from 'node:test'

const site = 'https://tendctl.dev'
const read = path => readFileSync('dist/' + path, 'utf8')
const locations = xml => Array.from(xml.matchAll(/<loc>([^<]+)<\/loc>/g), m => m[1])
const urls = locations(read('sitemap.xml'))
const benchmarks = existsSync('dist/benchmarks/index.html')

test('robots points to a sitemap of the homepage, docs and published viewer', () => {
  assert.ok(read('robots.txt').includes(`Sitemap: ${site}/sitemap.xml`))
  const docs = locations(read('docs/sitemap-index.xml')).flatMap(url =>
    locations(read(new URL(url).pathname.slice(1))))
  const expected = [site + '/', ...docs]
  if (benchmarks) expected.push(site + '/benchmarks/')
  assert.deepEqual(urls, expected.sort())
})

test('each search result has a distinct title, canonical URL and share preview', () => {
  const titles = new Set()
  for (const url of urls) {
    const page = read(new URL(url).pathname.slice(1) + 'index.html')
    const title = page.match(/<title>([^<]+)<\/title>/)?.[1]
    assert.ok(title && !titles.has(title), url)
    titles.add(title)
    assert.ok(page.includes(`rel="canonical" href="${url}"`), url)
    assert.ok(page.includes(`property="og:url" content="${url}"`), url)
    assert.ok(page.includes(`property="og:image" content="${site}/social.png"`), url)
    assert.match(page, /name="description" content="[^"]+"/, url)
  }
  assert.ok(existsSync('dist/social.png'))
})

test('the documentation index only links to published pages and data', () => {
  const guide = read('llms.txt')
  assert.equal(guide.includes(site + '/benchmarks/'), benchmarks)
  for (const [, link] of guide.matchAll(/\]\((https:\/\/tendctl\.dev\/[^)]+)\)/g)) {
    const path = new URL(link).pathname
    if (path.endsWith('/')) assert.ok(urls.includes(link), link)
    else assert.ok(existsSync('dist' + path), link)
  }
})
