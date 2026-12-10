#!/usr/bin/env node
// Renders docs/media/demo.html deterministically into:
//   - docs/media/neoswitch-demo.mp4 (1920x1080, 30fps, H.264)
//   - docs/media/neoswitch-demo.gif (960x540, 12fps, 2-pass palette)
// Requires Node >= 22 (built-in WebSocket/fetch), Google Chrome/Chromium, and ffmpeg.

import { spawn } from 'node:child_process';
import { existsSync, mkdtempSync, rmSync, statSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const __dirname = dirname(fileURLToPath(import.meta.url));
const HTML_PATH = resolve(__dirname, 'demo.html');
const MP4_PATH = resolve(__dirname, 'neoswitch-demo.mp4');
const GIF_PATH = resolve(__dirname, 'neoswitch-demo.gif');

const WIDTH = 1920;
const HEIGHT = 1080;
const FPS = 30;

function findChrome() {
  const candidates = [
    process.env.CHROME_PATH,
    '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',
    '/Applications/Chromium.app/Contents/MacOS/Chromium',
    '/usr/bin/google-chrome',
    '/usr/bin/chromium',
    '/usr/bin/chromium-browser',
  ].filter(Boolean);
  for (const p of candidates) {
    if (existsSync(p)) return p;
  }
  throw new Error('Google Chrome or Chromium not found; set CHROME_PATH');
}

class CDPClient {
  constructor(ws) {
    this.ws = ws;
    this.nextId = 1;
    this.pending = new Map();
    this.listeners = new Map();
    ws.addEventListener('message', (ev) => {
      const msg = JSON.parse(ev.data);
      if (msg.id) {
        const p = this.pending.get(msg.id);
        if (p) {
          this.pending.delete(msg.id);
          if (msg.error) p.reject(new Error(msg.error.message));
          else p.resolve(msg.result);
        }
      } else if (msg.method) {
        const list = this.listeners.get(msg.method);
        if (list) for (const fn of list) fn(msg.params);
      }
    });
  }
  send(method, params = {}) {
    const id = this.nextId++;
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      this.ws.send(JSON.stringify({ id, method, params }));
    });
  }
  once(method) {
    return new Promise((resolve) => {
      const list = this.listeners.get(method) || [];
      const fn = (params) => {
        const idx = list.indexOf(fn);
        if (idx >= 0) list.splice(idx, 1);
        resolve(params);
      };
      list.push(fn);
      this.listeners.set(method, list);
    });
  }
}

async function waitForPort(chrome) {
  return new Promise((resolve, reject) => {
    let buf = '';
    const onData = (chunk) => {
      buf += chunk.toString();
      const m = buf.match(/DevTools listening on ws:\/\/127\.0\.0\.1:(\d+)\//);
      if (m) {
        chrome.stderr.off('data', onData);
        resolve(Number(m[1]));
      }
    };
    chrome.stderr.on('data', onData);
    chrome.once('exit', (code) => reject(new Error(`Chrome exited early (${code}): ${buf}`)));
  });
}

function runCmd(cmd, args) {
  return new Promise((resolve, reject) => {
    const p = spawn(cmd, args, { stdio: ['ignore', 'pipe', 'pipe'] });
    let err = '';
    p.stderr.on('data', (c) => { err += c.toString(); });
    p.once('exit', (code) => {
      if (code === 0) resolve();
      else reject(new Error(`${cmd} failed (${code}): ${err.slice(-600)}`));
    });
  });
}

async function main() {
  const chromeBin = findChrome();
  const userDataDir = mkdtempSync(join(tmpdir(), 'neoswitch-render-'));
  const chrome = spawn(chromeBin, [
    '--headless=new',
    '--disable-gpu',
    '--no-sandbox',
    '--disable-dev-shm-usage',
    '--hide-scrollbars',
    '--remote-debugging-port=0',
    `--user-data-dir=${userDataDir}`,
    `--window-size=${WIDTH},${HEIGHT}`,
    'about:blank',
  ], { stdio: ['ignore', 'ignore', 'pipe'] });

  try {
    const port = await waitForPort(chrome);
    const targets = await (await fetch(`http://127.0.0.1:${port}/json/list`)).json();
    const page = targets.find((t) => t.type === 'page');
    if (!page) throw new Error('No page target from Chrome');

    const ws = new WebSocket(page.webSocketDebuggerUrl);
    await new Promise((res, rej) => {
      ws.addEventListener('open', res, { once: true });
      ws.addEventListener('error', rej, { once: true });
    });

    const cdp = new CDPClient(ws);
    await cdp.send('Page.enable');
    await cdp.send('Emulation.setDeviceMetricsOverride', {
      width: WIDTH,
      height: HEIGHT,
      deviceScaleFactor: 1,
      mobile: false,
    });

    const loaded = cdp.once('Page.loadEventFired');
    const url = `${pathToFileURL(HTML_PATH).href}?manual=1`;
    await cdp.send('Page.navigate', { url });
    await loaded;
    await cdp.send('Runtime.evaluate', { expression: 'document.fonts.ready', awaitPromise: true });

    const durRes = await cdp.send('Runtime.evaluate', { expression: 'window.__DURATION' });
    const duration = Number(durRes.result.value);
    const totalFrames = Math.round(duration * FPS);
    console.log(`Rendering ${totalFrames} frames (${duration}s @ ${FPS}fps)...`);

    const ff = spawn('ffmpeg', [
      '-y',
      '-f', 'image2pipe',
      '-vcodec', 'png',
      '-framerate', String(FPS),
      '-i', '-',
      '-c:v', 'libx264',
      '-pix_fmt', 'yuv420p',
      '-profile:v', 'high',
      '-level', '4.0',
      '-crf', '22',
      '-preset', 'slow',
      '-movflags', '+faststart',
      '-colorspace', 'bt709',
      '-color_primaries', 'bt709',
      '-color_trc', 'bt709',
      MP4_PATH,
    ], { stdio: ['pipe', 'ignore', 'pipe'] });

    let ffErr = '';
    ff.stderr.on('data', (c) => { ffErr += c.toString(); });

    for (let i = 0; i < totalFrames; i++) {
      const t = i / FPS;
      await cdp.send('Runtime.evaluate', { expression: `window.__seek(${t.toFixed(6)})` });
      const { data } = await cdp.send('Page.captureScreenshot', { format: 'png' });
      const buf = Buffer.from(data, 'base64');
      if (!ff.stdin.write(buf)) {
        await new Promise((r) => ff.stdin.once('drain', r));
      }
      if ((i + 1) % 150 === 0 || i + 1 === totalFrames) {
        console.log(`  frame ${i + 1}/${totalFrames}`);
      }
    }

    ff.stdin.end();
    await new Promise((res, rej) => {
      ff.once('exit', (code) => code === 0 ? res() : rej(new Error(`ffmpeg mp4 failed (${code}): ${ffErr.slice(-600)}`)));
    });
    ws.close();

    console.log('Encoding GIF (960x540 @ 12fps, 2-pass palette)...');
    const palettePath = join(userDataDir, 'palette.png');
    await runCmd('ffmpeg', [
      '-y', '-i', MP4_PATH,
      '-vf', 'fps=12,scale=960:-1:flags=lanczos,palettegen=max_colors=64:stats_mode=diff',
      palettePath,
    ]);
    await runCmd('ffmpeg', [
      '-y', '-i', MP4_PATH, '-i', palettePath,
      '-lavfi', 'fps=12,scale=960:-1:flags=lanczos[x];[x][1:v]paletteuse=dither=none:diff_mode=rectangle',
      '-loop', '0',
      GIF_PATH,
    ]);

    const mp4Size = (statSync(MP4_PATH).size / 1024).toFixed(0);
    const gifSize = (statSync(GIF_PATH).size / 1024).toFixed(0);
    console.log(`Done: neoswitch-demo.mp4 (${mp4Size} KB), neoswitch-demo.gif (${gifSize} KB)`);
  } finally {
    if (chrome.exitCode === null) {
      const exited = new Promise((r) => chrome.once('exit', r));
      chrome.kill('SIGTERM');
      await Promise.race([exited, new Promise((r) => setTimeout(r, 2000))]);
      if (chrome.exitCode === null) chrome.kill('SIGKILL');
    }
    rmSync(userDataDir, { recursive: true, force: true, maxRetries: 5, retryDelay: 100 });
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
