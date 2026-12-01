// Local form receiver. The Go test checks the decoded values and file digest.
const http = require('node:http');
const http2 = require('node:http2');
const {createHash} = require('node:crypto');
const server = process.argv[2] === 'http/2' ? http2.createServer() : http.createServer();

server.on('request', async (req, res) => {
  try {
    const data = await new Response(req, {
      headers: {'content-type': req.headers['content-type']}
    }).formData();
    const parts = [];
    for (const [key, value] of data) {
      if (typeof value === 'string') {
        parts.push([key, value]);
      } else {
        const digest = createHash('sha256');
        for await (const chunk of value.stream()) digest.update(chunk);
        parts.push([key, value.name, String(value.size), digest.digest('hex')]);
      }
    }
    res.end(JSON.stringify({
      version: req.httpVersionMajor,
      length: req.headers['content-length'] ?? '',
      transferEncoding: req.headers['transfer-encoding'] ?? '',
      parts
    }));
  } catch (error) {
    res.writeHead(400);
    res.end(String(error));
  }
});
server.listen(0, '127.0.0.1', () => console.log(server.address().port));
