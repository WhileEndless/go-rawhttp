// Loopback RFC 8441 peer for TestNodeHTTP2WebSocket.
const http2 = require('node:http2');
const WebSocket = require('ws');

const fs = require('node:fs');
const settings = {enableConnectProtocol: true};
const [certPath, keyPath] = process.argv.slice(2);
const server = certPath
  ? http2.createSecureServer({cert: fs.readFileSync(certPath), key: fs.readFileSync(keyPath), ciphers: 'ECDHE-RSA-AES128-GCM-SHA256', allowHTTP1: true, settings})
  : http2.createServer({settings});
if (certPath) {
  const upgrade = new WebSocket.WebSocketServer({noServer: true});
  upgrade.on('headers', (headers, request) => {
    headers.push('X-Peer-Cipher: ' + request.socket.getCipher().standardName);
  });
  server.on('upgrade', (req, socket, head) => {
    if (req.url !== '/upgrade' || socket.alpnProtocol !== 'http/1.1') throw new Error('unexpected Upgrade');
    upgrade.handleUpgrade(req, socket, head, ws => {
      ws.once('message', (data, binary) => ws.send(data, {binary}));
    });
  });
}
server.on('stream', (stream, headers) => {
  if (headers[':method'] !== 'CONNECT' || headers[':protocol'] !== 'websocket' ||
      headers[':path'] !== '/echo%2Fbytes?value=%2B' ||
      headers['sec-websocket-protocol'] !== 'binary.echo' ||
      headers['sec-websocket-version'] !== '13') {
    throw new Error('unexpected CONNECT headers');
  }
  const session = stream.session;
  if (certPath && session.socket.alpnProtocol !== 'h2') throw new Error('expected h2 ALPN');
  const response = {':status': 200, 'sec-websocket-protocol': 'binary.echo'};
  if (certPath) response['x-peer-cipher'] = session.socket.getCipher().standardName;
  stream.respond(response);
  const ws = new WebSocket(null, undefined, {autoPong: true, closeTimeout: 2000});
  ws.on('message', (data, binary) => {
    if (!binary || data.length !== 128 * 1024) throw new Error('unexpected message');
    for (let i = 0; i < data.length; i++) {
      if (data[i] !== i % 251) throw new Error('payload mismatch at ' + i);
    }
    ws.send(data, {binary: true}, (err) => {
      if (err) throw err;
      ws.close(1000, 'received');
    });
  });
  ws.on('close', (code, reason) => {
    if (code !== 1000 || reason.toString() !== 'received') throw new Error('unexpected close reply');
    session.close();
    server.close();
  });
  ws.setSocket(stream, Buffer.alloc(0), {maxPayload: 256 * 1024});
});
server.listen(0, '127.0.0.1', () => console.log(server.address().port));
