// Turns Playwright's JSON results into GIFs and the PR comment (plans/11b-e2e-tests.md).
//   node e2e-report.mjs <results.json> <out-dir> <pr-number> <sha> <repo owner/name> <run-url> [--no-gif]
// Writes <out-dir>/pr-<n>/<sha7>/<slug>.gif and <out-dir>/comment.md. Needs ffmpeg unless --no-gif.
import { execFileSync } from 'node:child_process'
import { mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'

const [resultsPath, outDir, pr, sha, repo, runUrl] = process.argv.slice(2)
const makeGifs = !process.argv.includes('--no-gif')
const short = sha.slice(0, 7)
const mediaDir = join(outDir, `pr-${pr}`, short)
mkdirSync(mediaDir, { recursive: true })

function* specs(suite) {
  for (const s of suite.specs ?? []) yield s
  for (const child of suite.suites ?? []) yield* specs(child)
}

const rows = []
for (const top of JSON.parse(readFileSync(resultsPath, 'utf8')).suites ?? []) {
  for (const spec of specs(top)) {
    const test = spec.tests?.[0]
    const result = test?.results?.at(-1)
    const video = result?.attachments?.find((a) => a.name === 'video')?.path
    const slug = spec.title.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '').slice(0, 60)
    const status = test?.status === 'expected' ? 'passed' : test?.status === 'skipped' ? 'skipped' : 'failed'
    const retried = (test?.results?.length ?? 1) > 1
    let gif = null
    if (makeGifs && video) {
      try {
        execFileSync(
          'ffmpeg',
          ['-y', '-loglevel', 'error', '-i', video, '-vf',
           'fps=8,scale=800:-1:flags=lanczos,split[a][b];[a]palettegen=max_colors=128[p];[b][p]paletteuse', '-loop', '0',
           join(mediaDir, `${slug}.gif`)],
          { stdio: 'inherit' },
        )
        gif = `${slug}.gif`
      } catch {
        console.error(`could not convert the video of "${spec.title}"`)
      }
    }
    rows.push({ title: spec.title, status, retried, gif })
  }
}

const failed = rows.filter((r) => r.status === 'failed').length
const passed = rows.filter((r) => r.status === 'passed').length
const icon = (s) => (s === 'passed' ? '✅' : s === 'skipped' ? '⏭️' : '❌')
const raw = (f) => `https://github.com/${repo}/raw/e2e-media/pr-${pr}/${short}/${f}`

const lines = [
  '<!-- e2e-videos -->',
  `## E2E tests: ${failed ? `❌ ${failed} failed` : `✅ ${passed} passed`}`,
  '',
  `Commit \`${short}\` · [workflow run and full-quality videos](${runUrl}) · real Stripe test mode`,
  '',
]
for (const r of rows) {
  const note = r.retried ? ' (passed on retry)' : ''
  const summary = `${icon(r.status)} ${r.title}${r.status === 'passed' ? note : ''}`
  if (!r.gif) {
    lines.push(`- ${summary} (no video)`, '')
    continue
  }
  lines.push(`<details${r.status === 'passed' ? '' : ' open'}><summary>${summary}</summary>`, '', `![${r.title}](${raw(r.gif)})`, '', '</details>', '')
}
lines.push('_Recordings show the page only. They are replaced on every push and removed when the PR closes._')
writeFileSync(join(outDir, 'comment.md'), lines.join('\n') + '\n')
console.log(`${passed} passed, ${failed} failed, ${rows.filter((r) => r.gif).length} gifs`)
