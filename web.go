package main

const indexHTML = `<!doctype html>
<html lang="id">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>tempfile — temp file sederhana</title>
<style>
  :root { color-scheme: light dark; --bg:#f6f7f9; --card:#fff; --fg:#1c2024; --muted:#6b7280; --line:#d9dde3; --accent:#2563eb; --accent-fg:#fff; --err:#b91c1c; --ok:#047857; }
  @media (prefers-color-scheme: dark) { :root { --bg:#0f1115; --card:#171a21; --fg:#e6e8ec; --muted:#9aa3af; --line:#2a2f3a; --accent:#3b82f6; --err:#f87171; --ok:#34d399; } }
  * { box-sizing: border-box; }
  body { margin: 0; min-height: 100vh; display: grid; place-items: center; padding: 24px; background: var(--bg); color: var(--fg); font: 15px/1.5 system-ui, -apple-system, "Segoe UI", Roboto, sans-serif; }
  main { width: 100%; max-width: 620px; background: var(--card); border: 1px solid var(--line); border-radius: 14px; padding: 28px; }
  h1 { margin: 0 0 4px; font-size: 22px; letter-spacing: -0.02em; }
  .sub { margin: 0 0 20px; color: var(--muted); font-size: 14px; }
  .drop { display: grid; place-items: center; text-align: center; min-height: 132px; padding: 20px; border: 1.5px dashed var(--line); border-radius: 10px; cursor: pointer; transition: border-color .15s, background .15s; word-break: break-all; }
  .drop:hover, .drop.over { border-color: var(--accent); background: color-mix(in srgb, var(--accent) 8%, transparent); }
  .drop small { display: block; color: var(--muted); margin-top: 6px; }
  .row { display: flex; gap: 10px; align-items: center; margin-top: 14px; }
  .keyrow { display: flex; gap: 10px; align-items: center; margin-bottom: 12px; }
  .keyrow label { font-size: 14px; color: var(--muted); white-space: nowrap; }
  input[type=password] { flex: 1; min-width: 0; padding: 9px 12px; border: 1px solid var(--line); border-radius: 8px; background: transparent; color: var(--fg); font: inherit; }
  input[type=password]:focus { outline: 2px solid color-mix(in srgb, var(--accent) 45%, transparent); outline-offset: 1px; border-color: var(--accent); }
  button { border: 1px solid var(--line); background: transparent; color: var(--fg); border-radius: 8px; padding: 9px 16px; font: inherit; cursor: pointer; }
  button:disabled { opacity: .5; cursor: not-allowed; }
  button.primary { background: var(--accent); border-color: var(--accent); color: var(--accent-fg); }
  #bar { flex: 1; height: 8px; border-radius: 99px; background: var(--line); overflow: hidden; }
  #fill { height: 100%; width: 0; background: var(--accent); transition: width .1s; }
  #status { margin-top: 12px; font-size: 14px; min-height: 21px; }
  #status.err { color: var(--err); }
  #result { margin-top: 16px; padding: 14px; border: 1px solid var(--line); border-radius: 10px; background: color-mix(in srgb, var(--ok) 7%, transparent); }
  #result a { color: var(--accent); word-break: break-all; font-weight: 500; }
  #meta { color: var(--muted); font-size: 13px; margin: 6px 0 12px; }
  footer { margin-top: 20px; padding-top: 14px; border-top: 1px solid var(--line); color: var(--muted); font-size: 13px; }
  code { background: color-mix(in srgb, var(--fg) 8%, transparent); padding: 1px 5px; border-radius: 4px; }
</style>
</head>
<body>
<main>
  <h1>tempfile</h1>
  <p class="sub">Upload file, dapat link download langsung. File otomatis dihapus setelah {{.TTL}}. Maks {{.MaxUpload}} per file, {{.UploadLimit}} upload/menit dan {{.DownloadLim}} download/menit per IP.</p>

  <form id="form">
    {{if .RequireKey}}
    <div class="keyrow">
      <label for="apikey">API key</label>
      <input type="password" id="apikey" placeholder="diperlukan untuk upload" autocomplete="off" spellcheck="false">
    </div>
    {{end}}
    <label id="drop" class="drop" for="file">
      <span id="dropText">Klik atau tarik file ke sini</span>
      <small>maks {{.MaxUpload}}</small>
      <input type="file" id="file" name="file" hidden>
    </label>
    <div class="row">
      <button type="submit" id="btn" class="primary" disabled>Upload</button>
      <div id="bar" hidden><div id="fill"></div></div>
    </div>
  </form>

  <div id="status" role="status"></div>

  <div id="result" hidden>
    <a id="link" href="#" target="_blank" rel="noopener"></a>
    <div id="meta"></div>
    <button type="button" id="copy">Salin link</button>
  </div>

  <footer>
    Atau lewat terminal:<br>
    <code id="curl">curl -F "file=@namafile" /upload</code>
  </footer>
</main>
<script>
(() => {
  const form = document.getElementById('form');
  const input = document.getElementById('file');
  const drop = document.getElementById('drop');
  const dropText = document.getElementById('dropText');
  const btn = document.getElementById('btn');
  const bar = document.getElementById('bar');
  const fill = document.getElementById('fill');
  const statusEl = document.getElementById('status');
  const result = document.getElementById('result');
  const link = document.getElementById('link');
  const meta = document.getElementById('meta');
  const copy = document.getElementById('copy');
  const keyInput = document.getElementById('apikey');
  const uploadURL = 'upload';
  const curlCmd = 'curl -F "file=@namafile" ' + location.origin + '/upload';
  document.getElementById('curl').textContent = keyInput ? curlCmd + ' -H "X-API-Key: <API_KEY>"' : curlCmd;

  if (keyInput) {
    try { keyInput.value = sessionStorage.getItem('tempfile_apikey') || ''; } catch (_) {}
    keyInput.addEventListener('input', () => {
      try { sessionStorage.setItem('tempfile_apikey', keyInput.value); } catch (_) {}
    });
  }

  const fmt = n => {
    const u = ['B', 'KB', 'MB', 'GB', 'TB'];
    let i = 0;
    while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
    return (i ? n.toFixed(1) : n) + ' ' + u[i];
  };
  const pick = () => input.files[0];
  const update = () => {
    const f = pick();
    dropText.textContent = f ? f.name + ' (' + fmt(f.size) + ')' : 'Klik atau tarik file ke sini';
    btn.disabled = !f;
  };
  const setError = msg => { statusEl.textContent = msg; statusEl.className = 'err'; };

  input.addEventListener('change', update);
  ['dragenter', 'dragover'].forEach(ev => drop.addEventListener(ev, e => { e.preventDefault(); drop.classList.add('over'); }));
  ['dragleave', 'drop'].forEach(ev => drop.addEventListener(ev, e => { e.preventDefault(); drop.classList.remove('over'); }));
  drop.addEventListener('drop', e => {
    const f = e.dataTransfer.files[0];
    if (!f) return;
    const dt = new DataTransfer();
    dt.items.add(f);
    input.files = dt.files;
    update();
  });

  form.addEventListener('submit', e => {
    e.preventDefault();
    const f = pick();
    if (!f) return;
    if (keyInput && !keyInput.value.trim()) {
      statusEl.textContent = 'API key wajib diisi untuk upload';
      statusEl.className = 'err';
      keyInput.focus();
      return;
    }
    statusEl.textContent = '';
    statusEl.className = '';
    result.hidden = true;
    bar.hidden = false;
    fill.style.width = '0%';
    btn.disabled = true;

    const xhr = new XMLHttpRequest();
    // Kirim ukuran file sebagai hint supaya server bisa preallocate blok disk.
    xhr.open('POST', uploadURL + '?size=' + encodeURIComponent(f.size));
    xhr.responseType = 'json';
    if (keyInput) xhr.setRequestHeader('X-API-Key', keyInput.value.trim());
    xhr.upload.onprogress = ev => {
      if (ev.lengthComputable) fill.style.width = (ev.loaded / ev.total * 100).toFixed(1) + '%';
    };
    xhr.onload = () => {
      btn.disabled = false;
      if (xhr.status === 201 && xhr.response) {
        fill.style.width = '100%';
        show(xhr.response);
      } else {
        bar.hidden = true;
        const r = xhr.response;
        setError((r && r.error) || ('upload gagal (HTTP ' + xhr.status + ')'));
      }
    };
    xhr.onerror = () => {
      btn.disabled = false;
      bar.hidden = true;
      setError('upload gagal: koneksi terputus');
    };

    const fd = new FormData();
    fd.append('file', f, f.name);
    xhr.send(fd);
  });

  function show(r) {
    const url = new URL(r.url, location.href).href;
    link.href = url;
    link.textContent = url;
    meta.textContent = fmt(r.size) + ' · ' + r.name + ' · kedaluwarsa ' + new Date(r.expires_at).toLocaleString();
    result.hidden = false;
  }

  copy.addEventListener('click', async () => {
    try {
      await navigator.clipboard.writeText(link.href);
      copy.textContent = 'Tersalin!';
    } catch (_) {
      copy.textContent = 'Salin manual';
    }
    setTimeout(() => { copy.textContent = 'Salin link'; }, 1500);
  });
})();
</script>
</body>
</html>
`
