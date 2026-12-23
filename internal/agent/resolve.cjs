const fs = require('node:fs')
const http = require('node:http')
const { spawn } = require('node:child_process')
const input = JSON.parse(fs.readFileSync('/manifest'))
const safe = { name: 'build-input', version: '1.0.0' }
for (const group of ['dependencies', 'devDependencies', 'optionalDependencies', 'peerDependencies']) {
  if (!input[group]) continue
  for (const [name, spec] of Object.entries(input[group])) {
    if (!/^(@[\w-][\w.-]*\/)?[\w-][\w.-]*$/.test(name) ||
        typeof spec !== 'string' || !/^[a-z0-9.*~^<>= +|-]+$/i.test(spec)) process.exit(1)
  }
  safe[group] = input[group]
}
fs.writeFileSync('package.json', JSON.stringify(safe))
const pending = []
require('node:readline').createInterface({ input: process.stdin }).on('line', line => {
  const res = pending.shift()
  res.setHeader('Content-Type','application/json')
  res.end(line)
})
const server = http.createServer((req, res) => {
  if (req.method !== 'GET') process.exit(1)
  const name = decodeURIComponent(req.url.slice(1))
  if (!/^(@[\w-][\w.-]*\/)?[\w-][\w.-]*$/.test(name)) process.exit(1)
  pending.push(res)
  console.log(name)
})
server.listen(0, '127.0.0.1', () => {
  const registry = 'http://127.0.0.1:' + server.address().port
  const child = spawn('npm',['install','--package-lock-only','--ignore-scripts','--no-audit','--no-fund',
    '--fetch-retries=0','--registry='+registry],{stdio:'ignore'})
  child.on('exit', code => {
    if (code !== 0) process.exit(1)
    const lock = JSON.parse(fs.readFileSync('package-lock.json'))
    for (const p of Object.values(lock.packages)) {
      if (p.resolved?.startsWith(registry + '/')) p.resolved = 'https://registry.npmjs.org' + p.resolved.slice(registry.length)
    }
    process.stdout.write(JSON.stringify(lock)+'\n', () => process.exit(0))
  })
})
