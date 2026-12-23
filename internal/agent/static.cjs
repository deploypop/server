const fs = require('node:fs')
const http = require('node:http')
const path = require('node:path')
http.createServer((req,res) => {
  if (!['GET','HEAD'].includes(req.method)) return res.writeHead(405).end()
  try {
    const url = new URL(req.url,'http://localhost')
    const file = path.resolve('/app','.' + decodeURIComponent(url.pathname))
    if (file !== '/app' && !file.startsWith('/app/')) return res.writeHead(404).end()
    const name = fs.statSync(file).isDirectory() ? path.join(file,'index.html') : file
    if (!fs.statSync(name).isFile()) return res.writeHead(404).end()
    const types = {'.html':'text/html; charset=utf-8','.css':'text/css','.js':'text/javascript',
      '.mjs':'text/javascript','.json':'application/json','.svg':'image/svg+xml','.png':'image/png',
      '.jpg':'image/jpeg','.jpeg':'image/jpeg','.webp':'image/webp','.wasm':'application/wasm',
      '.woff2':'font/woff2','.ico':'image/x-icon'}
    res.setHeader('Content-Type',types[path.extname(name)] || 'application/octet-stream')
    fs.createReadStream(name).on('error',() => res.destroy()).pipe(res)
  } catch { res.writeHead(404).end() }
}).listen(Number(process.env.PORT),'0.0.0.0')
