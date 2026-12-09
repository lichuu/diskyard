// A pretend alert destination on loopback: answers every POST to /ok with
// 204 and to anything else with 403, and appends each request's path and
// body, one JSON line each, to the file named by its argument. It prints
// its port and runs until it is killed.
// Usage: node hook.js LOGFILE
const http = require('http');
const fs = require('fs');

const log = process.argv[2];
http
  .createServer((req, res) => {
    let body = '';
    req.on('data', (c) => (body += c));
    req.on('end', () => {
      fs.appendFileSync(log, JSON.stringify({ method: req.method, path: req.url, body }) + '\n');
      res.writeHead(req.url.startsWith('/ok') ? 204 : 403);
      res.end();
    });
  })
  .listen(0, '127.0.0.1', function () {
    console.log(this.address().port);
  });
