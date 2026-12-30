// k6 script: visitors of WordPress or BookStack. Nine of ten visits read a
// page, one saves something. compare.py starts it and reads the JSON it prints.
import http from 'k6/http'
import { sleep } from 'k6'
import exec from 'k6/execution'
import { Counter, Trend } from 'k6/metrics'

const host = { Host: 'bench.test' }, sides = __ENV.SIDES.split(',')
const visitors = Number(__ENV.VISITORS || 0), rate = Number(__ENV.RATE || 0), seconds = Number(__ENV.SECONDS), pause = Number(__ENV.PAUSE || 0)
const page = new Trend('page', true), inTime = new Counter('in_time'), failed = new Counter('failed'), saved = new Counter('saved')

const load = visitors
  ? { executor: 'constant-vus', vus: visitors, duration: `${seconds}s`, gracefulStop: '30s' }
  : { executor: 'constant-arrival-rate', rate, timeUnit: '1s', duration: `${seconds}s`, preAllocatedVUs: 100, maxVUs: 400, gracefulStop: '30s' }

export const options = {
  scenarios: Object.fromEntries(sides.map((side) => [side, Object.assign({ env: { SIDE: side }, tags: { side } }, load)])),
  // Thresholds that always hold make k6 report the numbers of each side.
  thresholds: Object.fromEntries(sides.flatMap((side) => [[`page{side:${side}}`, ['max>=0']], ...['in_time', 'failed', 'saved'].map((name) => [`${name}{side:${side}}`, ['count>=0']])])),
  summaryTrendStats: ['count', 'med', 'p(95)', 'p(99)', 'max'],
  setupTimeout: '120s',
  // Apache gives every open browser connection a PHP process. Behind a proxy, as
  // here, a visitor who reads does not hold one.
  noConnectionReuse: true,
}

// tags: benchmark_web
function get(url, headers) {
  return http.get(url, { headers: Object.assign({}, host, headers), redirects: 0, jar: new http.CookieJar() })
}

// tags: benchmark_web
function post(url, body, headers) {
  return http.post(url, body, { headers: Object.assign({}, host, headers), redirects: 0, jar: new http.CookieJar() })
}

// tags: benchmark_web
function pick(list) {
  return list[Math.floor(Math.random() * list.length)]
}

// keep adds the cookies of an answer to a browser's cookies.
// tags: benchmark_web
function keep(cookies, answer) {
  for (const [name, values] of Object.entries(answer.cookies)) cookies[name] = values[values.length - 1].value
  return answer
}

// tags: benchmark_web
function cookieHeader(cookies) {
  return { Cookie: Object.entries(cookies).map(([name, value]) => `${name}=${value}`).join('; ') }
}

const wordpress = {
  // tags: benchmark_web, wordpress
  login(base) {
    const cookies = { wordpress_test_cookie: 'WP%20Cookie%20check' }
    keep(cookies, post(`${base}/wp-login.php`, { log: 'admin', pwd: 'bench-only-admin', testcookie: '1' }, cookieHeader(cookies)))
    const me = cookieHeader(cookies), nonce = get(`${base}/wp-admin/admin-ajax.php?action=rest-nonce`, me).body
    if (!/^[0-9a-f]{10}$/.test(nonce)) throw new Error(`WordPress login failed: ${String(nonce).slice(0, 80)}`)
    return { users: [Object.assign({ 'X-WP-Nonce': nonce, 'Content-Type': 'application/json' }, me)] }
  },
  // tags: benchmark_web, wordpress
  read(base) {
    const path = pick(['/', '/?paged=2', '/?s=lorem', '/index.php?rest_route=/wp/v2/posts', '/?cat=1', '/?feed=rss2', '/?p=10', '/?p=20', '/?p=30'])
    const answer = get(base + path)
    return answer.status === 200 && answer.body.length > 500 ? answer : null
  },
  // tags: benchmark_web, wordpress
  write(base, me) {
    const answer = post(`${base}/index.php?rest_route=/wp/v2/posts`, JSON.stringify({ title: `Bench ${__ENV.RUN}`, content: 'x'.repeat(2000), status: 'draft' }), me)
    return answer.status === 201 ? answer : null
  },
}

const bookstack = {
  // tags: benchmark_web, bookstack
  login(base) {
    const api = { Authorization: 'Token bench-token:bench-only-secret', 'Content-Type': 'application/json' }
    const list = () => get(`${base}/api/pages?count=120&filter[name:like]=Page%25`, api).json().data
    if (list().length === 0) {
      for (let b = 1; b <= 8; b++) {
        const book = post(`${base}/api/books`, JSON.stringify({ name: `Book ${b}` }), api).json()
        for (let p = 1; p <= 15; p++) post(`${base}/api/pages`, JSON.stringify({ book_id: book.id, name: `Page ${b}.${p}`, html: `<h2>Part ${p}</h2>` + '<p>Lorem ipsum dolor sit amet.</p>'.repeat(60) }), api)
      }
    }
    const users = []
    for (let i = 0; i < 10; i++) { // ten browsers, shared by all visitors
      const cookies = {}, token = /name="_token" value="([^"]+)"/.exec(keep(cookies, get(`${base}/login`)).body)[1]
      keep(cookies, post(`${base}/login`, { _token: token, email: 'admin@admin.com', password: 'password' }, cookieHeader(cookies)))
      const home = keep(cookies, get(`${base}/books`, cookieHeader(cookies)))
      if (home.status !== 200) throw new Error(`BookStack login failed: ${home.status}`)
      users.push(Object.assign({ 'X-CSRF-TOKEN': /name="token" content="([^"]+)"/.exec(home.body)[1], 'Content-Type': 'application/json' }, cookieHeader(cookies)))
    }
    return { users, pages: list().map((p) => ({ id: p.id, path: `/books/${p.book_slug}/page/${p.slug}` })) }
  },
  // tags: benchmark_web, bookstack
  read(base, me, site) {
    const answer = get(base + pick([pick(site.pages).path, pick(site.pages).path, pick(site.pages).path, '/search?term=Part', '/books', '/']), { Cookie: me.Cookie })
    return answer.status === 200 ? answer : null
  },
  // tags: benchmark_web, bookstack
  write(base, me, site) {
    const answer = post(`${base}/comment/${pick(site.pages).id}`, JSON.stringify({ html: `<p>Bench ${__ENV.RUN}</p>`, parent_id: null }), me)
    return answer.status === 200 ? answer : null
  },
}

const app = { wordpress, bookstack }[__ENV.APP]

// tags: benchmark_web
export function setup() {
  const sites = {}
  for (const side of sides) {
    sites[side] = app.login(`http://${side}`)
    for (let i = 0; i < 30; i++) app.read(`http://${side}`, sites[side].users[0], sites[side]) // fill the PHP code cache
  }
  return sites
}

// tags: benchmark_web
export default function (sites) {
  const base = `http://${__ENV.SIDE}`, site = sites[__ENV.SIDE], me = pick(site.users), write = Math.random() < 0.1
  if (pause && exec.vu.iterationInScenario === 0) sleep(Math.random() * pause) // visitors do not arrive together
  const answer = write ? app.write(base, me, site) : app.read(base, me, site)
  if (!answer) failed.add(1)
  else {
    page.add(answer.timings.duration)
    if (write) saved.add(1)
    if (Date.now() - exec.scenario.startTime <= seconds * 1000) inTime.add(1)
  }
  if (pause) sleep(pause * (0.5 + Math.random()))
}

// tags: benchmark_web
export function handleSummary(data) {
  const result = {}
  for (const side of sides) {
    const of = (name) => (data.metrics[`${name}{side:${side}}`] || { values: {} }).values, times = of('page')
    result[side] = {
      good_pages: times.count || 0, failed: of('failed').count || 0, saved: of('saved').count || 0,
      pages_per_second: +((of('in_time').count || 0) / seconds).toFixed(1),
      median_ms: Math.round(times.med || 0), p95_ms: Math.round(times['p(95)'] || 0), p99_ms: Math.round(times['p(99)'] || 0), longest_ms: Math.round(times.max || 0),
    }
  }
  return { stdout: `RESULT ${JSON.stringify(result)}\n` }
}
