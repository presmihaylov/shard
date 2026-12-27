// Checks a running image of the site: addresses with and without a slash, file types, caching, and every redirect in vercel.json.
import { readFileSync, readdirSync } from 'node:fs';

const base = process.argv[2];
const site = new URL('../', import.meta.url);
const { redirects } = JSON.parse(readFileSync(new URL('vercel.json', site), 'utf8'));
const asset = readdirSync(new URL('dist/_astro/', site)).find((name) => name.endsWith('.css'));

const short = 'public, max-age=0, must-revalidate';
const pages = [
	['/', 200, 'text/html'],
	['/docs', 200, 'text/html'],
	['/docs/', 200, 'text/html'],
	['/docs/install', 200, 'text/html'],
	['/docs/install.md', 200, 'text/markdown; charset=utf-8'],
	['/install', 200, 'text/plain; charset=utf-8'],
	['/pagefind/pagefind.js', 200, 'text/javascript'],
	[`/_astro/${asset}`, 200, 'text/css', 'public, max-age=31536000, immutable'],
	['/nope', 404, 'text/html'],
	['/docs/nope', 404, 'text/html'],
];

const get = (path) => fetch(base + path, { redirect: 'manual' });
const problems = [];
const same = (path, what, got, want) => {
	if (got !== want) problems.push(`${path}: ${what} is ${got}, not ${want}`);
};

for (let tries = 0; tries < 20; tries++) {
	const up = await get('/').catch(() => null);
	if (up) break;
	await new Promise((done) => setTimeout(done, 500));
}

for (const [path, status, type, cache = short] of pages) {
	const res = await get(path);
	same(path, 'the status', res.status, status);
	same(path, 'the cache-control', res.headers.get('cache-control'), cache);
	const got = res.headers.get('content-type') ?? '';
	if (!got.startsWith(type)) problems.push(`${path}: the type is ${got}, not ${type}`);
}

const notFound = await (await get('/nope')).text();
same('/nope', 'the page', notFound, readFileSync(new URL('dist/404.html', site), 'utf8'));

for (const { source, destination } of redirects) {
	const res = await get(source);
	same(source, 'the status', res.status, 308);
	same(source, 'the target', res.headers.get('location'), destination);
}

for (const problem of problems) console.error(problem);
console.log(`${pages.length} pages and ${redirects.length} redirects checked, ${problems.length} problems`);
process.exit(problems.length ? 1 : 0);
