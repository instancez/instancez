// Run after `npm run build`.
import { existsSync, readFileSync, readdirSync, statSync } from 'node:fs';
import { join, relative } from 'node:path';
import { fileURLToPath } from 'node:url';

const dist = fileURLToPath(new URL('../dist/', import.meta.url));
const SITE = 'https://docs.instancez.ai';
const walk = (d) => readdirSync(d).flatMap((f) => {
	const p = join(d, f);
	return statSync(p).isDirectory() ? walk(p) : [p];
});
const read = (rel) => (existsSync(join(dist, rel)) ? readFileSync(join(dist, rel), 'utf8') : '');
const exists = (path) => {
	const clean = decodeURIComponent(path.split(/[?#]/)[0]);
	const p = join(dist, clean);
	return clean.endsWith('/') ? existsSync(join(p, 'index.html')) : existsSync(p) && (statSync(p).isFile() || existsSync(join(p, 'index.html')));
};
const bad = [];

const files = walk(dist);
const pages = files.filter((f) => f.endsWith('.html'));
for (const file of pages) {
	const rel = relative(dist, file);
	const html = readFileSync(file, 'utf8');
	const url = `${SITE}/${rel.replace(/index\.html$/, '').replace(/^404\.html$/, '404/')}`;
	const canonical = [...html.matchAll(/<link rel="canonical" href="([^"]*)"/g)].map((m) => m[1]);
	if (canonical.length !== 1 || canonical[0] !== url) bad.push(`${rel}: canonical ${canonical.join() || 'missing'}, want ${url}`);
	for (const tag of ['og:title', 'og:description', 'og:url', 'og:image'])
		if (!html.includes(`property="${tag}"`)) bad.push(`${rel}: missing ${tag}`);
	let org = false;
	for (const m of html.matchAll(/<script type="application\/ld\+json">([\s\S]*?)<\/script>/g)) {
		try {
			org ||= JSON.parse(m[1])['@type'] === 'Organization';
		} catch {
			bad.push(`${rel}: invalid JSON-LD`);
		}
	}
	if (!org) bad.push(`${rel}: no Organization JSON-LD`);
	for (const m of html.matchAll(/<a\b[^>]*?\shref="(\/(?!\/)[^"]*)"/g))
		if (!exists(m[1])) bad.push(`${rel}: broken link ${m[1]}`);
}
if (!pages.length) bad.push('no pages built');

for (const f of files.filter((f) => /\.(html|txt|md)$/.test(f)))
	if (readFileSync(f, 'utf8').includes('instancez.github.io')) bad.push(`${relative(dist, f)}: links instancez.github.io`);

if (!read('robots.txt').includes(`Sitemap: ${SITE}/sitemap-index.xml`)) bad.push('robots.txt does not declare the sitemap');

const sitemap = read('sitemap-0.xml');
const locs = [...sitemap.matchAll(/<loc>([^<]+)<\/loc>/g)].map((m) => m[1]);
if (!locs.includes(`${SITE}/`)) bad.push('sitemap lacks the home page');
for (const loc of locs) if (!exists(loc.slice(SITE.length))) bad.push(`sitemap lists a missing page ${loc}`);

const llms = read('llms.txt');
if (!/^# instancez\n\n> [^\n]+\n\n/.test(llms)) bad.push('llms.txt must start with an H1 and a one-line summary');
const links = [...llms.matchAll(/^- \[[^\]]+\]\((https:\/\/[^)]+)\): \S/gm)].map((m) => m[1]);
if (!llms.includes('## Docs') || links.length < 10) bad.push('llms.txt has no described Docs links');
for (const l of links) if (l.startsWith(SITE) && !exists(l.slice(SITE.length))) bad.push(`llms.txt links a missing page ${l}`);
for (const slug of ['supabase-js-compatible-backends', 'backend-with-mcp-for-claude-code', 'supabase-alternatives'])
	if (!llms.includes(`https://instancez.ai/blog/${slug}/`)) bad.push(`llms.txt misses ${slug}`);

if (!/open-source backend as a service \(BaaS\)/.test(read('index.html'))) bad.push('home page lacks the definition sentence');

if (bad.length) {
	console.error(bad.slice(0, 40).join('\n'));
	console.error(`${bad.length} problem(s)`);
	process.exit(1);
}
console.log(`check-seo: ${pages.length} pages OK`);
