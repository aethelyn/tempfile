# tempfile

Temp file service sederhana pakai Go (stdlib saja, tanpa dependency eksternal): upload file lewat
`curl`/HTTP API, dapat link download langsung, file disimpan di disk **maksimal 1 jam** lalu
dihapus otomatis. Hanya API (tanpa homepage/web UI).

- Upload via `POST /upload` (`multipart/form-data` atau raw body)
- Link download langsung (`Content-Disposition: attachment`, dukung `Range`/resume)
- File disimpan di disk pada mountpoint terbesar yang terdeteksi otomatis saat boot
- File dihapus otomatis setelah 1 jam; scanner menyapu seluruh direktori tiap 30 detik
- Upload bisa dikunci API key (`TEMPFILE_API_KEY`); download tetap publik
- Link download bisa diarahkan ke CDN / reverse proxy lewat `TEMPFILE_CDN_URL`; upload tetap ke origin
- Maks upload default **25 MiB**, di-stream append-only ke disk, tidak pernah ditampung utuh di RAM
- Rate limit sederhana per IP: upload 10/menit, download 120/menit; `X-Forwarded-*` hanya dipercaya
  dari proxy/CDN yang terdaftar di `TEMPFILE_TRUSTED_PROXIES` (koneksi langsung ke origin selalu
  memakai IP asli)
- Docker image distroless ±4.6 MB, jalan sebagai nonroot

## Daftar isi

- [Quick start](#quick-start)
- [Cara pakai](#cara-pakai) (kontrak pemakaian untuk AI/otomasi: [`USAGE.md`](USAGE.md))
- [Konfigurasi](#konfigurasi)
- [Referensi API](#referensi-api)
- [Docker](#docker)
- [Cara kerja](#cara-kerja)
- [Troubleshooting](#troubleshooting)
- [Development](#development)

## Quick start

### Docker (disarankan)

```sh
docker build -t tempfile:distroless .
cp .env.example .env              # isi TEMPFILE_API_KEY / TEMPFILE_CDN_URL kalau perlu
docker run -d --name tempfile -p 8080:8080 \
  -v tempfile-data:/data \
  --env-file .env \
  tempfile:distroless
docker logs tempfile              # lihat penyimpanan, free space, konfigurasi aktif
```

Tes cepat (tanpa homepage; `GET /` → `404`):

```sh
curl -F "file=@foto.jpg" http://localhost:8080/upload
```

### Go langsung

```sh
go run .                          # default :8080, TTL 1h, simpan di mountpoint terbesar
# atau dengan env:
set -a; source .env; set +a && go run .
# atau build binary:
go build -o tempfile . && ./tempfile
```

Contoh log startup:

```text
penyimpanan : /mnt/data/tempfile-data (auto: mountpoint terbesar)
ruang disk  : 137.8 GB bebas dari 285.1 GB total di /mnt/data/tempfile-data
ttl         : 1h0m0s | scan cleanup tiap 30s | maks upload: 25.0 MiB
cdn url     : (otomatis dari request)
upload auth : terbuka (tanpa API key)
trust proxy : nonaktif (X-Forwarded-* diabaikan, IP diambil dari koneksi langsung)
upload mode : normal (upload via CDN/proxy diizinkan)
rate limit  : upload 10/menit, download 120/menit per IP
mendengarkan: :8080
```

## Cara pakai

> [`USAGE.md`](USAGE.md) adalah spesifikasi pemakaian yang ditulis khusus supaya mudah dipahami
> AI/agen otomasi: tabel endpoint, skema request/response, hint ukuran, katalog pesan error
> verbatim, aturan retry, invariant, dan daftar kesalahan umum. Ringkasan untuk manusia di bawah.

Server tidak menyajikan homepage: `GET /` mengembalikan `404`. Semua interaksi lewat endpoint API
di bawah.

### Upload lewat curl

```sh
# multipart, tanpa API key
curl -F "file=@foto.jpg" http://localhost:8080/upload

# multipart, dengan API key
curl -H "X-API-Key: $TEMPFILE_API_KEY" -F "file=@foto.jpg" http://localhost:8080/upload

# multipart + hint ukuran (server bisa preallocate blok disk & tolak lebih awal kalau kegedean)
curl -H "X-API-Key: $TEMPFILE_API_KEY" \
     -H "X-File-Size: $(stat -c%s foto.jpg)" \
     -F "file=@foto.jpg" http://localhost:8080/upload

# raw body (Content-Length otomatis dipakai sebagai ukuran; nama dari ?name= atau X-Filename)
curl -H "X-API-Key: $TEMPFILE_API_KEY" \
     --data-binary @foto.jpg "http://localhost:8080/upload?name=foto.jpg"
```

Respons (`201 Created`):

```json
{
  "id": "k3J9xQ2mAbCd",
  "name": "foto.jpg",
  "size": 12345,
  "url": "https://cdn.example.com/f/k3J9xQ2mAbCd/foto.jpg",
  "path": "/f/k3J9xQ2mAbCd/foto.jpg",
  "expires_at": "2026-12-20T20:00:00Z",
  "expires_in_seconds": 3600
}
```

- `url` → link download siap pakai. Kalau `TEMPFILE_CDN_URL` diset, ini mengarah ke CDN;
  kalau tidak, dibentuk dari host request.
- `path` → path relatif di server ini (`/f/<id>/<nama>`), berguna kalau mau menyusun URL sendiri.
- `expires_at` → waktu kedaluwarsa (UTC, RFC 3339).

Ambil link-nya langsung dari JSON:

```sh
URL=$(curl -sS -H "X-API-Key: $TEMPFILE_API_KEY" -F "file=@foto.jpg" http://localhost:8080/upload | jq -r .url)
curl -OJ "$URL"                   # download langsung dengan nama asli
```

### Download

```sh
curl -OJ http://localhost:8080/f/k3J9xQ2mAbCd/foto.jpg   # -OJ: simpan dengan nama dari header
curl -C - -O http://localhost:8080/f/k3J9xQ2mAbCd/foto.jpg  # resume kalau terputus (Range)
```

Bagian `nama` di URL hanya untuk mempercantik URL; nama file asli diambil dari index server.
Download tidak butuh API key. Kalau file sudah lewat 1 jam → `404`.

### Kesehatan & statistik

```sh
curl http://localhost:8080/healthz
```

```json
{
  "status": "ok",
  "files": 2,
  "bytes": 4096,
  "dir": "/mnt/data/tempfile-data",
  "ttl": "1h0m0s",
  "cleanup_interval": "30s",
  "last_cleanup_scan": "2026-12-20T12:02:19.523332773Z",
  "cdn_url": "https://cdn.example.com",
  "max_upload": 26214400,
  "disk_free_bytes": 148600000000,
  "disk_total_bytes": 306000000000,
  "uptime": "2m10s"
}
```

## Konfigurasi

Semua lewat environment variable. Salin [`.env.example`](.env.example) untuk daftar lengkap siap
isi. Aplikasi Go **tidak** membaca `.env` otomatis: muat manual (`set -a; source .env; set +a`)
atau pakai `docker run --env-file .env`.

| Env | Default | Keterangan |
| --- | --- | --- |
| `TEMPFILE_ADDR` | `:8080` | alamat listen HTTP. Sengaja tidak mengikuti env `PORT` dari platform, supaya health check di port 8080 selalu cocok; health check: `GET /healthz` di port 8080 |
| `TEMPFILE_DIR` | *(auto)* | direktori penyimpanan. Kosong = deteksi otomatis mountpoint writable terbesar saat boot, lalu pakai `<mountpoint>/tempfile-data`. Di image Docker di-override ke `/data` (volume) |
| `TEMPFILE_TTL` | `1h` | umur file sebelum dihapus (format durasi Go: `1h`, `30m`, `90s`) |
| `TEMPFILE_CLEANUP_INTERVAL` | `30s` | interval scanner yang menyapu seluruh direktori penyimpanan |
| `TEMPFILE_MAX_UPLOAD` | `25MiB` | ukuran maksimum per file (`25MiB`, `512MiB`, `2GiB`, `500MB`, atau byte). Lewat batas → `413`, upload di-abort |
| `TEMPFILE_API_KEY` | *(kosong)* | kalau diset, upload wajib key (`X-API-Key`, `Authorization: Bearer`, atau `?key=`); kosong = upload terbuka. Download selalu publik |
| `TEMPFILE_CDN_URL` | *(kosong)* | base URL publik untuk link **download**, mis. `https://cdn.example.com` atau cukup `cdn.example.com` (otomatis `https://`). Upload tetap ke domain origin (`POST /upload`); kalau diset, `url` di respons mengarah ke CDN, `path` tetap relatif di origin (alias: `TEMPFILE_BASE_URL`) |
| `TEMPFILE_UPLOAD_PER_MIN` | `10` | rate limit upload per IP per menit (0 = nonaktif) |
| `TEMPFILE_DOWNLOAD_PER_MIN` | `120` | rate limit download per IP per menit (0 = nonaktif) |
| `TEMPFILE_TRUST_PROXY` | `false` | `true` kalau di belakang reverse proxy/CDN. `X-Forwarded-For/Proto/Host` **hanya** dipakai kalau IP koneksi langsung (peer) ada di `TEMPFILE_TRUSTED_PROXIES`; koneksi langsung ke origin selalu memakai IP asli peer walau ada header palsu |
| `TEMPFILE_TRUSTED_PROXIES` | *(kosong)* | daftar IP/CIDR proxy/CDN, pisahkan koma, mis. `127.0.0.1,::1,10.0.0.0/8`. Dipakai untuk memutuskan apakah `X-Forwarded-*` dipercaya (bila `TEMPFILE_TRUST_PROXY=true`) dan untuk mendeteksi upload via CDN (`TEMPFILE_UPLOAD_DIRECT_ONLY`) |
| `TEMPFILE_TRUSTED_PROXIES_URLS` | *(kosong)* | daftar URL (pisahkan koma) yang isinya IP/CIDR satu per baris; di-fetch saat startup lalu digabung ke daftar trusted proxies. Untuk CacheFly pakai feed resmi: `https://cachefly.cachefly.net/ips/cdn.txt,https://cachefly.cachefly.net/ips/rproxy.txt`. Gagal fetch = warning, server tetap jalan |
| `TEMPFILE_UPLOAD_DIRECT_ONLY` | `false` | `true` = tolak `POST /upload` yang datang via CDN/proxy dengan `403`; upload hanya diterima langsung ke origin. Deteksi: IP peer ada di daftar trusted proxies, atau `Host`/`X-Forwarded-Host` sama dengan host `TEMPFILE_CDN_URL`. Download tetap lewat CDN seperti biasa |

Contoh:

```sh
TEMPFILE_ADDR=:9000 \
TEMPFILE_TTL=30m \
TEMPFILE_MAX_UPLOAD=100MiB \
TEMPFILE_UPLOAD_PER_MIN=5 \
TEMPFILE_API_KEY=$(openssl rand -hex 24) \
TEMPFILE_CDN_URL=https://files.example.com \
go run .
```

## Referensi API

### `POST /upload`

Upload file. Body bisa `multipart/form-data` dengan field `file`, atau raw body (selain multipart).

**Autentikasi (opsional).** Wajib hanya kalau `TEMPFILE_API_KEY` diset. Key bisa dikirim lewat:

1. Header `X-API-Key: <key>` (disarankan)
2. Header `Authorization: Bearer <key>`
3. Query `?key=<key>`

Kurang key / salah → `401`.

**Nama file.** Multipart: dari `filename` part. Raw body: dari `?name=<nama>` atau header
`X-Filename`, default `file`. Nama disanitasi (tanpa path separator / karakter kontrol, dipotong
aman untuk filesystem). Nama asli tetap dipakai untuk `Content-Disposition` saat download.

**Hint ukuran (opsional, khusus multipart).** Karena multipart tidak membawa ukuran per-file,
Anda bisa memberi tahu server lewat `X-File-Size: <byte>`, `?size=<byte>`, atau header
`Content-Length` pada part. Untuk raw body, `Content-Length` HTTP otomatis dipakai.

- Tanpa hint: upload tetap jalan, di-stream biasa tanpa preallocation.
- Hint ≤ batas: blok disk di-reserve di awal (`fallocate` KEEP_SIZE), lalu jumlah byte yang
  dikirim diverifikasi harus sama persis dengan hint.
- Hint > `TEMPFILE_MAX_UPLOAD`: langsung `413` sebelum body dibaca.
- Hint ≠ byte yang benar-benar dikirim: `400`, file sementara dihapus, tidak ada yang tersimpan.

**Batas ukuran.** `TEMPFILE_MAX_UPLOAD` (default 25 MiB). Body di-stream; begitu batas terlewati
server berhenti membaca, menghapus file sementara, dan membalas `413`.

**Respons `201 Created`:**

| Field | Tipe | Keterangan |
| --- | --- | --- |
| `id` | string | ID acak 12 karakter (crypto/rand) |
| `name` | string | nama file yang sudah disanitasi |
| `size` | int | ukuran file dalam byte |
| `url` | string | link download langsung (pakai `TEMPFILE_CDN_URL` kalau diset) |
| `path` | string | path relatif `/f/<id>/<nama>` di server ini |
| `expires_at` | string | waktu kedaluwarsa, RFC 3339 UTC |
| `expires_in_seconds` | int | sisa umur dalam detik |

### `GET /f/{id}/{name}` (dan `GET /f/{id}`)

Download langsung. Mendukung `HEAD` dan `Range` (resume). Header penting:

- `Content-Disposition: attachment; filename="..."` → browser langsung mengunduh
- `Content-Type` dideteksi dari isi file, `X-Content-Type-Options: nosniff`
- `Cache-Control: no-store`

`{name}` hanya kosmetik; file diambil berdasarkan `{id}`.

### `GET /`

Tidak ada homepage/web UI: `GET /` (dan path lain yang tidak dikenal) mengembalikan `404`.
Hanya `POST /upload`, `GET /f/...`, dan `GET /healthz` yang dilayani.

### `GET /healthz`

Status JSON: jumlah file & byte tersimpan, direktori, TTL, interval cleanup, waktu scan terakhir,
CDN URL, batas upload, kapasitas disk (`disk_free_bytes`, `disk_total_bytes`), uptime.

### Status & error

Semua error di endpoint yang dikenal berbentuk JSON `{"error": "pesan"}`. Pengecualian: path/method
yang tidak dikenal (termasuk `GET /`) dijawab router Go dengan teks biasa (`404 page not found` /
`405 Method Not Allowed`).

| Status | Arti |
| --- | --- |
| `201` | upload sukses |
| `200` / `206` | download sukses / partial (Range) |
| `400` | request tidak valid: tidak ada file di field `file`, hint ukuran invalid, atau ukuran tidak cocok dengan hint |
| `401` | API key wajib tapi tidak dikirim, atau salah |
| `403` | upload ditolak karena `TEMPFILE_UPLOAD_DIRECT_ONLY=true` dan request datang via CDN/proxy (bukan langsung ke origin) |
| `404` | file tidak ditemukan atau sudah kedaluwarsa |
| `413` | file melebihi `TEMPFILE_MAX_UPLOAD` |
| `429` | kena rate limit; lihat header `Retry-After` |
| `500` | gagal menyimpan/membaca file (detail di log server) |

## Docker

Multi-stage build: `golang:1.27.4-bookworm` untuk kompilasi statis (`CGO_ENABLED=0`), runtime
`gcr.io/distroless/static-debian12:nonroot` (tanpa shell, tanpa package manager, uid 65532).

```sh
docker build -t tempfile:distroless .
docker run -d --name tempfile -p 8080:8080 \
  -v tempfile-data:/data \
  --env-file .env \
  tempfile:distroless
```

- **Direktori data**: di container `TEMPFILE_DIR=/data` diset default dan `VOLUME /data`
  dideklarasikan, karena user nonroot tidak bisa membuat direktori baru di mountpoint host pada
  umumnya. Untuk memakai auto-detect mountpoint terbesar saat boot, kosongkan env-nya:
  `-e TEMPFILE_DIR=` (pastikan mountpoint yang dipilih writable oleh uid 65532, mis. mount yang
  sudah di-`chown 65532:65532`, atau jalankan `--user 0`).
- **Ownership volume**: pakai named volume (seperti contoh) supaya ownership `65532:65532` ikut
  terwarisi. Untuk bind mount dari host: `chown 65532:65532 <dir>` atau jalankan dengan
  `--user $(id -u):$(id -g)`.
- **`/tmp` di dalam container**: `/tmp` ada dengan mode `1777` (bisa ditulis nonroot), tapi itu
  bagian dari overlay root filesystem container — ukurannya mengikuti storage Docker di host,
  bukan tmpfs terpisah. Hasil cek di mesin ini: total 68.35 GB, free 14.58 GB (sama dengan `/`),
  sedangkan `/dev/shm` tmpfs 64 MiB. Aplikasi tidak memakai `/tmp` untuk menyimpan file upload;
  upload selalu ditulis ke direktori penyimpanan (`/data`).
- **Health check**: image tidak punya shell/`curl`, jadi tidak ada `HEALTHCHECK` bawaan; probe
  HTTP `GET /healthz` dari orchestrator/load balancer.
- **Free space**: log startup menampilkan ruang bebas di lokasi penyimpanan, dan `/healthz`
  memuat `disk_free_bytes` / `disk_total_bytes`.

## Cara kerja

### Pemilihan direktori penyimpanan (auto-detect saat boot)

1. Baca `/proc/mounts`.
2. Lewati pseudo-fs (`tmpfs`, `proc`, `sysfs`, `devtmpfs`, `squashfs`, `overlay` tetap dipakai,
   dll) dan mount read-only.
3. Untuk tiap kandidat, `statfs` → total blok terbesar, lalu cek bisa ditulis (coba buat direktori
   + file probe).
4. Dipilih yang pertama (terbesar) yang writable → `<mountpoint>/tempfile-data`.
5. Kalau tidak ada yang cocok → fallback ke `$TMPDIR/tempfile-data`.

`TEMPFILE_DIR` kalau diset selalu menang (tidak ada auto-detect).

### File di disk

- Nama: `<id>.<nama asli>`, ID 12 karakter acak dari `crypto/rand`.
- Saat boot, direktori dipindai untuk membangun ulang index (file dari proses sebelumnya yang
  sudah lewat TTL langsung dihapus; sisa `.tmp-*` dibersihkan).
- Kedaluwarsa = `mtime + TTL`.

### Upload: append-only + preallocate, tanpa buffer utuh di RAM

- Payload ditulis ke file tersembunyi `.tmp-<id>` yang dibuka dengan
  `O_WRONLY|O_CREATE|O_EXCL|O_APPEND` (mode `0600`) dalam chunk 64 KiB (satu buffer per upload
  dari `sync.Pool`). File hanya di-append, lalu di-rename atomik setelah selesai — tidak pernah
  ada file setengah jadi yang terlihat dan tidak ada payload utuh di memori.
- Kalau ukuran sudah diketahui: ditolak `413` di awal bila melebihi batas, blok disk di-reserve
  dengan `fallocate(FALLOC_FL_KEEP_SIZE)` (ukuran file tetap 0, jadi append-only tetap berlaku;
  best effort — fs tanpa fallocate lanjut tanpa reservasi), lalu jumlah byte akhirnya diverifikasi
  sebelum di-rename.
- Kalau ukuran tidak diketahui: chunk ditulis sampai batas; begitu chunk berikutnya membuat total
  melewati batas → `413`, file sementara dihapus. Batas body juga dijaga `http.MaxBytesReader`.
- Multipart diparse streaming (`MultipartReader`), bukan `ParseMultipartForm`.
- Download memakai `http.ServeContent` langsung dari `*os.File` (di Linux lewat `sendfile`).
- Hasil ukur: upload + download file 20 MiB, RSS proses tetap ±6 MiB; di tengah upload 20 MiB
  terlihat logical size ±12 MB sementara blok teralokasi sudah 20 MiB.

### Cleanup TTL

- `Sweep` berjalan saat boot dan tiap `TEMPFILE_CLEANUP_INTERVAL` (default 30 detik).
- Setiap sweep membaca *semua* entry direktori penyimpanan dan menghapus yang
  `mtime + TTL <= sekarang`, termasuk file yatim dan sisa `.tmp-*` lama yang terputus.
- Request download untuk file yang sudah lewat TTL langsung `404` meskipun sweep belum lewat.
- Jadi tidak ada file yang hidup jauh melebihi TTL (paling lambat TTL + interval sweep).

### Rate limit

Token bucket in-memory per IP, terpisah untuk upload dan download. Kapasitas burst = nilai
per menit (`TEMPFILE_UPLOAD_PER_MIN`, `TEMPFILE_DOWNLOAD_PER_MIN`), lalu terisi kembali secara
bertahap. Lewat batas → `429` + `Retry-After`.

Penentuan IP klien saat ada proxy/CDN:

- Default (`TEMPFILE_TRUST_PROXY=false`): `X-Forwarded-*` selalu diabaikan; IP = peer TCP langsung.
  Cocok kalau upload hanya lewat domain origin (main URL).
- `TEMPFILE_TRUST_PROXY=true` + `TEMPFILE_TRUSTED_PROXIES`: server mengecek apakah koneksi datang
  **langsung** atau **via proxy/CDN**.
  - Peer ada di daftar trusted proxies (request via CDN/proxy): IP diambil dari hop paling kanan
    `X-Forwarded-For` yang bukan trusted proxy; `X-Forwarded-Proto/Host` juga dipakai untuk URL.
  - Peer tidak ada di daftar (koneksi langsung ke origin): `X-Forwarded-*` diabaikan total; IP =
    peer asli. Klien yang mengirim `X-Forwarded-For` palsu langsung ke origin tidak bisa
    memalsukan IP-nya.
  - Kalau `TEMPFILE_TRUSTED_PROXIES` kosong, semua `X-Forwarded-*` diabaikan (server mencatat
    peringatan di log startup).

### API key

Kalau `TEMPFILE_API_KEY` diset, hanya `POST /upload` yang dikunci. Perbandingan key memakai
`subtle.ConstantTimeCompare`. Pemeriksaan dilakukan setelah rate limit (membatasi percobaan
tebak key) dan sebelum body dibaca.

### CDN URL (upload ke origin, download lewat CDN)

Alur yang didukung: **upload selalu ke domain origin** (`POST <origin>/upload`), sedangkan
**link download diarahkan ke CDN**. Kalau `TEMPFILE_CDN_URL` diset (mis.
`https://atempfile.cachefly.net`, atau cukup `atempfile.cachefly.net` — otomatis diberi
`https://`), field `url` di respons upload memakai `<CDN>/f/<id>/<nama>`, sedangkan field `path`
tetap path di origin (`/f/<id>/<nama>`) dan server ini tetap melayani `/f/...` (dipakai CDN untuk
mengambil file dari origin).

Yang perlu disiapkan di sisi CDN: arahkan `atempfile.cachefly.net` ke origin server ini dan
teruskan path `/f/*` (termasuk `Range` dan header `Content-Disposition`).

Contoh konfigurasi lengkap untuk pola **upload ke origin (main URL), download lewat CacheFly**,
tanpa perlu tahu daftar IP CacheFly:

```sh
TEMPFILE_CDN_URL=https://atempfile.cachefly.net
TEMPFILE_TRUST_PROXY=true
TEMPFILE_TRUSTED_PROXIES_URLS=https://cachefly.cachefly.net/ips/cdn.txt,https://cachefly.cachefly.net/ips/rproxy.txt
TEMPFILE_UPLOAD_DIRECT_ONLY=true
TEMPFILE_API_KEY=<opsional, pengaman tambahan>
```

Cara kerjanya:

- `TEMPFILE_TRUSTED_PROXIES_URLS` mengambil daftar IP resmi CacheFly (`cdn.txt` + `rproxy.txt`)
  saat startup, jadi tidak ada IP yang perlu di-hardcode. Di log muncul
  `trusted proxies: https://cachefly.cachefly.net/ips/cdn.txt -> 10 IP/CIDR (...)` dan baris
  `trust proxy : aktif, X-Forwarded-* hanya dipercaya dari ...`.
- **Download via CDN**: peer ada di daftar CacheFly → IP klien diambil dari `X-Forwarded-For`,
  sehingga rate limit download dihitung per user (bukan per IP CDN).
- **Upload via CDN**: peer ada di daftar CacheFly (atau `Host`/`X-Forwarded-Host` = host CDN) →
  ditolak `403` oleh `TEMPFILE_UPLOAD_DIRECT_ONLY=true`.
- **Upload langsung ke origin**: peer bukan IP CDN dan `Host` = host origin → diizinkan, tetap
  dihitung dari IP peer asli (tidak bisa di-spoof lewat `X-Forwarded-For`).

Kalau setelah deploy log request menunjukkan peer bukan IP CacheFly (mis. platform PaaS
menganonimkan koneksi CDN ke IP internal), deteksi via peer tidak akan kena; `TEMPFILE_UPLOAD_DIRECT_ONLY`
masih mengecek `Host`/`X-Forwarded-Host`, dan pengaman paling andal adalah `TEMPFILE_API_KEY`
(CDN tidak punya key) atau aturan di panel CDN agar hanya meneruskan `GET /f/*`.

## Troubleshooting

| Gejala | Penyebab & solusi |
| --- | --- |
| Upload `401` | `TEMPFILE_API_KEY` diset tapi key tidak dikirim/salah. Kirim `-H "X-API-Key: <key>"`. |
| Upload `413` | File > `TEMPFILE_MAX_UPLOAD` (default 25 MiB), atau hint `X-File-Size`/`?size=` > batas. Naikkan env-nya atau hapus hint. |
| Upload `400` | Tidak ada file di field `file`; hint ukuran invalid; atau hint tidak sama dengan byte yang dikirim. |
| Upload `403` | `TEMPFILE_UPLOAD_DIRECT_ONLY=true` dan request terdeteksi datang via CDN/proxy (IP peer ada di daftar trusted proxies, atau Host / `X-Forwarded-Host` = host `TEMPFILE_CDN_URL`). Upload langsung ke main URL/origin. Kalau salah deteksi, periksa baris `trusted proxies` / `trust proxy` di log startup. |
| Download `404` | File tidak ada atau sudah lewat TTL (1 jam). Cek `expires_at` di respons upload. |
| `429` | Kena rate limit per IP. Tunggu sesuai `Retry-After`, atau naikkan `TEMPFILE_*_PER_MIN`. Di belakang proxy/CDN set `TEMPFILE_TRUST_PROXY=true` + `TEMPFILE_TRUSTED_PROXIES` berisi IP/CIDR proxy; kalau kosong, semua request dihitung dari IP peer (proxy/CDN). |
| Semua klien terkena limit yang sama saat lewat CDN/proxy | `TEMPFILE_TRUST_PROXY=false`, atau daftar trusted proxies kosong / tidak memuat IP peer proxy/CDN. Set `TEMPFILE_TRUSTED_PROXIES_URLS` (mis. feed CacheFly) atau isi `TEMPFILE_TRUSTED_PROXIES`; cek log startup baris `trust proxy` dan pastikan feed berhasil di-fetch. |
| Feed `TEMPFILE_TRUSTED_PROXIES_URLS` gagal diambil saat startup | Hanya warning; server tetap jalan dengan `TEMPFILE_TRUSTED_PROXIES` manual. Cek URL/akses jaringan keluar dari container; restart untuk fetch ulang (feed diambil sekali saat boot). |
| Download via CDN kena `429` padahal user berbeda-beda | Berarti IP klien belum terbaca dari `X-Forwarded-For` (peer bukan di daftar trusted proxies atau `TEMPFILE_TRUST_PROXY=false`), jadi semua user berbagi bucket IP CDN. Lihat baris log `trust proxy` dan baris `request` (IP terakhir). Alternatif cepat: `TEMPFILE_DOWNLOAD_PER_MIN=0` atau naikkan nilainya. |
| `GET /` → `404` | Memang disengaja: tidak ada homepage/web UI. Pakai `POST /upload`, `GET /f/...`, `GET /healthz`. |
| Link download mengarah ke localhost / host internal | Set `TEMPFILE_CDN_URL` ke URL publik. |
| Deploy PaaS: instance exit code 1 saat start / health check gagal | Cek baris log pertama (`konfigurasi: ...` atau `penyimpanan ...`). `TEMPFILE_CDN_URL` boleh tanpa `https://` (otomatis). App listen di `:8080` (env `PORT` platform diabaikan) dan health check-nya `GET /healthz` di port 8080; ubah port hanya lewat `TEMPFILE_ADDR` kalau platform memang minta port lain. |
| Docker: permission denied saat menulis `/data` | Bind mount harus dimiliki uid 65532 (`chown 65532:65532 <dir>`) atau jalankan `--user $(id -u):$(id -g)`. |
| Docker: auto-detect tidak jalan / milih overlay | Container default-nya `TEMPFILE_DIR=/data`. Untuk auto-detect: `-e TEMPFILE_DIR=` dan pastikan mountpoint target writable oleh uid 65532 (atau `--user 0`). |
| Ingin ganti lokasi penyimpanan | Set `TEMPFILE_DIR=/path/lain` (harus writable oleh user yang menjalankan). |
| File lama masih ada setelah restart | File dengan `mtime + TTL` belum lewat akan di-index ulang dan tetap bisa di-download sampai kedaluwarsa; itu memang perilaku yang diinginkan. |

## Development

```sh
go vet ./...          # static check
go test ./...         # semua test (storage, rate limit, handler, streaming RAM, dll)
go test -race ./...
gofmt -l .
```

Struktur file:

| File | Isi |
| --- | --- |
| `main.go` | config env, auto-detect mountpoint, log startup (termasuk free space), sweep loop, graceful shutdown |
| `storage.go` | `Store`: index file, `Save` append-only + preallocate, `Sweep`, sanitasi nama |
| `prealloc_linux.go` / `prealloc_other.go` | `fallocate(FALLOC_FL_KEEP_SIZE)` di Linux, no-op di platform lain |
| `handlers.go` | route HTTP: `POST /upload`, `GET /f/{id}/{name}`, `/healthz`, API key, rate limit, cek direct vs trusted proxy |
| `ratelimit.go` | token bucket per IP |
| `*_test.go` | unit + HTTP test (termasuk uji tidak ada buffering utuh di RAM & trust proxy) |
| `Dockerfile` / `.dockerignore` | multi-stage build → distroless nonroot |
| `.env.example` | contoh semua environment variable |
| `USAGE.md` | kontrak pemakaian untuk AI/otomasi: endpoint, skema respons, error verbatim, aturan retry, invariant, kesalahan umum |
