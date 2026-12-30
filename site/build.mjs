// Assemble a single static site after Astro has built docs/dist.
import { execFileSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import { cpSync, mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs'

async function download({ tag, sha256 }) {
  if (!/^site-[0-9a-f]{40}$/.test(tag)) throw new Error('Invalid benchmark release tag')
  const url = `https://github.com/pimlicolabs/tend-benchmarks/releases/download/${tag}/benchmarks.tar.gz`
  const response = await fetch(url)
  if (!response.ok) throw new Error(`${url} returned ${response.status}`)
  const archive = Buffer.from(await response.arrayBuffer())
  if (createHash('sha256').update(archive).digest('hex') !== sha256) {
    throw new Error(`Checksum mismatch for ${tag}`)
  }
  return archive
}

// Navigation belongs to the host site. Resolve homepage anchors from /benchmarks/.
function withNavigation(viewer, home) {
  const styles = home.match(/<style id="site-nav-styles">.*?<\/style>/s)[0]
  const header = home.match(/<header\b.*?<\/header>/s)[0]
    .replace('href="#top"', 'href="/"')
    .replaceAll('href="#', 'href="/#')
    .replace('href="/benchmarks/"', 'href="/benchmarks/" aria-current="page"')
  const footer = home.match(/<footer\b.*?<\/footer>/s)[0]
  return viewer.replace('</head>', () => styles + '\n</head>')
    .replace('<!-- site header -->', () => header)
    .replace('<!-- site footer -->', () => footer)
}

function install(archive, home) {
  mkdirSync('dist/benchmarks')
  // Only write these four files. Never let the archive choose output paths.
  for (const file of ['index.html', 'style.css', 'app.js', 'data.json']) {
    const body = execFileSync('tar', ['-xzOf', '-', file], { input: archive, maxBuffer: 64 * 1024 * 1024 })
    if (!body.length) throw new Error(`Missing or empty benchmark file: ${file}`)
    if (file === 'data.json' && !JSON.parse(body).runs?.length) throw new Error('No benchmark runs')
    const output = file === 'index.html' ? withNavigation(body.toString(), home) : body
    writeFileSync(`dist/benchmarks/${file}`, output)
  }
}

const pin = JSON.parse(readFileSync('benchmarks.json', 'utf8'))
let home = readFileSync('index.html', 'utf8')
rmSync('dist', { recursive: true, force: true })
mkdirSync('dist')
if (process.argv[2] || pin !== null) {
  // An explicit local archive lets authors preview the next release before publishing it.
  install(process.argv[2] ? readFileSync(process.argv[2]) : await download(pin), home)
} else {
  // The first pin goes through review once a public archive exists.
  home = home.replace(/<!-- benchmarks -->[\s\S]*?<!-- \/benchmarks -->\n/g, '')
}
writeFileSync('dist/index.html', home)
cpSync('favicon.svg', 'dist/favicon.svg')
cpSync('docs/dist', 'dist/docs', { recursive: true })
