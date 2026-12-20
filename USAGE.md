# USAGE.md — spesifikasi pemakaian `tempfile` untuk AI / otomasi

Dokumen ini adalah sumber kebenaran ringkas tentang cara memakai server `tempfile`.
Format sengaja dibuat ketat (fakta eksplisit, nilai verbatim, tabel) supaya mudah diparse
oleh AI/agen otomasi. Untuk konfigurasi server, arsitektur, dan Docker lihat
[README.md](README.md).

## 1. Ringkasan

`tempfile` = layanan temp file: `POST /upload` menyimpan satu file sementara, mengembalikan
JSON berisi link download langsung. File otomatis dihapus setelah TTL (default 1 jam).
Download publik (tanpa auth); upload bisa diwajibkan API key (`TEMPFILE_API_KEY`).

- Base URL: `http://localhost:8080` (ganti dengan host server; di dokumen ini disebut `<BASE>`).
- Protokol: HTTP/1.1. Tanpa cookie, tanpa session, tanpa CSRF. Semua state ada di server.
- Format error: `{"error":"<pesan>"}` (JSON) untuk semua error di endpoint yang dikenal.
  Pengecualian: path/method yang tidak dikenal dijawab router Go dengan teks biasa
  `404 page not found` / `405 Method Not Allowed` (bukan JSON).
- Tidak ada endpoint list/hapus/update file. ID file tidak bisa ditebak (acak 12 karakter).

## 2. Endpoint (tabel kanonik)

| Method | Path | Auth | Fungsi | Sukses |
| --- | --- | --- | --- | --- |
| `POST` | `/upload` | opsional (wajib jika `TEMPFILE_API_KEY` diset) | upload satu file | `201` JSON |
| `GET`/`HEAD` | `/f/{id}` atau `/f/{id}/{name}` | tidak | download langsung (attachment, Range) | `200` / `206` bytes |
| `GET` | `/` | tidak | halaman HTML upload | `200` HTML |
| `GET` | `/healthz` | tidak | status & statistik server | `200` JSON |

Method lain pada path yang sama → `405` (teks biasa, ada header `Allow`). Path lain → `404`.

## 3. `POST /upload`

### 3.1 Request

Satu request = satu file. Pilih salah satu bentuk body:

| Bentuk | Syarat `Content-Type` | Field / nama file | Ukuran diketahui server |
| --- | --- | --- | --- |
| multipart | `multipart/form-data` | part `file` (FieldName **harus** `file`), nama dari `filename` part | opsional via hint (lihat 3.2); tanpa hint = tidak diketahui |
| raw body | selain `multipart/form-data` | `?name=<nama>` atau header `X-Filename`, default `file` | otomatis dari `Content-Length`; chunked = tidak diketahui |

Header opsional:

| Header / query | Nilai | Efek |
| --- | --- | --- |
| `X-API-Key: <key>` | string | auth upload (cara utama) |
| `Authorization: Bearer <key>` | string | auth upload (alternatif) |
| `?key=<key>` | string | auth upload (alternatif; hindari di produksi karena bisa masuk log proxy) |
| `X-File-Size: <byte>` | int ≥ 0 | hint ukuran (multipart) |
| `?size=<byte>` | int ≥ 0 | hint ukuran (multipart) |
| `?name=<nama>` | string | nama file untuk raw body |

Urutan nama file multipart: `filename` part multipart. Untuk raw: `?name=` → `X-Filename` → `file`.
Nama disanitasi server (path separator dibuang, karakter kontrol dihapus, `..`/`.` → `file`,
dipotong ≤ 180 byte). Anggap `name` di respons sebagai nilai final yang aman.

### 3.2 Hint ukuran (khusus multipart)

Sumber hint, urutan prioritas: `X-File-Size` → `?size=` → header `Content-Length` pada part.
Nilai bukan integer ≥ 0 → `400`.

| Kondisi | Perilaku server |
| --- | --- |
| hint ≤ `max_upload` dan byte terkirim == hint | `201`, file disimpan |
| hint > `max_upload` | `413` segera, body tidak dibaca |
| hint ≠ byte yang benar-benar terkirim | `400`, file sementara dihapus, tidak ada yang tersimpan |
| tidak ada hint | di-stream biasa; `413` begitu byte melewati `max_upload` |
| raw body (`Content-Length` diketahui) | seperti hint = `Content-Length` |

Hint murni optimisasi (preallocate blok disk + tolak cepat). Tidak wajib. Halaman web
mengirim `?size=` otomatis.

### 3.3 Auth upload

- Jika `TEMPFILE_API_KEY` **tidak diset** (default): upload terbuka.
- Jika **diset**: key harus sama persis dengan salah satu cara di tabel 3.1. Tidak ada key /
  key salah → `401`. Perbandingan constant-time. Auth dicek setelah rate limit.
- Download **tidak pernah** butuh API key.

### 3.4 Respons sukses: `201 Created`, `application/json; charset=utf-8`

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

| Field | Tipe | Semantik |
| --- | --- | --- |
| `id` | string | token opaque 12 karakter `[A-Za-z0-9_-]`; satu-satunya penentu file |
| `name` | string | nama file final (sudah disanitasi); dipakai untuk `Content-Disposition` |
| `size` | int | jumlah byte yang tersimpan |
| `url` | string | **URL download siap pakai (absolut).** Jika server diset `TEMPFILE_CDN_URL`, prefix = CDN; jika tidak, skema+host diambil dari request upload |
| `path` | string | path relatif di server ini: `/f/<id>/<url-escaped name>`; selalu bisa diunduh dari `<BASE>` |
| `expires_at` | string | RFC 3339 UTC; file dianggap kedaluwarsa pada/ setelah waktu ini |
| `expires_in_seconds` | int | sisa detik saat respons dibuat (≈ TTL) |

Aturan pakai untuk agen:
- Untuk membagikan link: pakai `url` apa adanya. Jangan parse/ubah komponennya.
- Untuk mengunduh dari server yang sama tanpa lewat CDN: `<BASE> + path`.
- Jangan membangun URL dari `id` + nama file lokal; `name` bisa berbeda dari nama asli.

## 4. `GET /f/{id}` dan `GET /f/{id}/{name}`

- Auth: tidak ada. `name` hanya kosmetik; server mencari berdasarkan `id`.
- Sukses: `200`, body = isi file, streaming (tidak pernah dibuffer utuh di memori).
- `HEAD` didukung (header sama, tanpa body). `Range` didukung → `206` (resume: `curl -C - -O`).
- Header respons penting:

| Header | Nilai |
| --- | --- |
| `Content-Type` | dideteksi dari 512 byte pertama isi file |
| `Content-Disposition` | `attachment; filename="<name>"` (nama non-ASCII pakai encoding RFC 2231) |
| `Content-Length` | ukuran file (atau panjang range) |
| `Accept-Ranges` | `bytes` |
| `X-Content-Type-Options` | `nosniff` |
| `Cache-Control` | `no-store` |

- ID tidak ada / format salah (bukan 12 `[A-Za-z0-9_-]`) / sudah lewat `expires_at` → `404`.
- Rate limit download per IP (default 120/menit) → `429` + `Retry-After: 5`.

## 5. `GET /` dan `GET /healthz`

`GET /` → HTML upload (drag & drop). Jika `TEMPFILE_API_KEY` diset, HTML memuat input
`id="apikey"` (type password) dan JS mengirim header `X-API-Key`; nilai key tidak pernah ada
di HTML. Tidak relevan untuk agen non-browser.

`GET /healthz` → `200` JSON. Semua field selalu ada kecuali `disk_*` (hanya jika `statfs` sukses):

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

| Field | Arti |
| --- | --- |
| `status` | selalu `"ok"` selama server hidup |
| `files`, `bytes` | jumlah & total ukuran file yang belum kedaluwarsa |
| `dir` | direktori penyimpanan aktif di server |
| `ttl`, `cleanup_interval`, `uptime` | string durasi Go (`1h0m0s`, `30s`, `2m10s`) |
| `max_upload` | batas ukuran per file dalam byte (default `26214400` = 25 MiB) |
| `cdn_url` | nilai `TEMPFILE_CDN_URL`; string kosong `""` jika tidak diset |
| `last_cleanup_scan` | waktu scan cleanup terakhir (UTC) |
| `disk_free_bytes`, `disk_total_bytes` | kapasitas fs lokasi `dir` (byte) |

## 6. Katalog error (verbatim)

Format body: `{"error":"<pesan>"}`. Tabel ini cocok-persiskan dengan output server.

| Status | Pesan `error` | Penyebab | Tindakan yang benar |
| --- | --- | --- | --- |
| `400` | `permintaan tidak valid: tidak ada file di field 'file'` | multipart tanpa part `file` ber-`filename` | kirim part dengan nama `file` |
| `400` | `permintaan tidak valid: ukuran file tidak valid: "<nilai>"` | hint `X-File-Size`/`?size=` bukan integer ≥ 0 | kirim integer byte, atau hapus hint |
| `400` | `ukuran file tidak sesuai dengan yang dideklarasikan` | hint ≠ byte aktual | kirim ukuran benar / hapus hint; jangan retry dengan hint sama |
| `400` | `upload terputus` | body terputus (EOF tak terduga) | ulangi upload dari awal |
| `401` | `API key wajib untuk upload (kirim header X-API-Key atau Authorization: Bearer)` | key tidak ada padahal server mewajibkan | tambahkan header `X-API-Key` |
| `401` | `API key salah` | key tidak cocok | perbaiki key; jangan brute-force (kena rate limit) |
| `404` | `file tidak ditemukan atau sudah kedaluwarsa` | ID salah / sudah lewat TTL | minta link baru; jangan retry |
| `413` | `file terlalu besar (maks <X>)` mis. `file terlalu besar (maks 25.0 MiB)` | ukuran > `max_upload` (atau hint > batas) | perkecil file / naikkan `TEMPFILE_MAX_UPLOAD`; jangan retry |
| `429` | `terlalu banyak upload dari IP ini (maks <N>/menit), coba lagi sebentar` | rate limit upload (default 10/menit/IP) | tunggu `Retry-After` detik (header; nilai `10`) lalu retry |
| `429` | `terlalu banyak download dari IP ini (maks <N>/menit), coba lagi sebentar` | rate limit download (default 120/menit/IP) | tunggu `Retry-After` detik (nilai `5`) lalu retry |
| `500` | `gagal menyimpan file` | I/O error server saat upload | retry terbatas; cek `/healthz` & log server |
| `500` | `gagal membaca file` | I/O error server saat download | retry terbatas |

Catatan: `<N>` diformat dengan `%g` (mis. `10`, `120`, `2`). `<X>` dari ukuran dalam basis 1024
(`25.0 MiB`, `512.0 MiB`, dst).

## 7. Batas, default, dan invariant

| Aturan | Default | Env pengubah |
| --- | --- | --- |
| Ukuran maks per file | 25 MiB (`26214400` byte) | `TEMPFILE_MAX_UPLOAD` |
| Umur file sejak upload selesai | 1 jam | `TEMPFILE_TTL` |
| File benar-benar dihapus dari disk | ≤ TTL + interval scan | `TEMPFILE_CLEANUP_INTERVAL` (default `30s`) |
| Rate limit upload | 10/menit/IP, burst 10 | `TEMPFILE_UPLOAD_PER_MIN` (`0` = nonaktif) |
| Rate limit download | 120/menit/IP, burst 120 | `TEMPFILE_DOWNLOAD_PER_MIN` (`0` = nonaktif) |
| API key upload | kosong = terbuka | `TEMPFILE_API_KEY` |
| Prefix link download | dari host request | `TEMPFILE_CDN_URL` |
| Alamat listen | `:8080` | `TEMPFILE_ADDR` |

Invariant yang boleh diandalkan agen:
1. Upload sukses (`201`) ⇒ file langsung bisa diunduh di `<BASE> + path` sampai `expires_at`.
2. `expires_at` lewat ⇒ `GET` selalu `404` (walau scanner belum sempat menghapus dari disk).
3. Rate limit dihitung per IP klien (di belakang proxy: IP dari `X-Forwarded-For` hanya jika
   server diset `TEMPFILE_TRUST_PROXY=true`; jika tidak, yang dihitung IP proxy).
4. Rate limit dicek **sebelum** auth dan sebelum body dibaca. `401`, `413` (hint), dan `429`
   terjadi tanpa mengonsumsi/menyimpan isi file.
5. `201` hanya dikembalikan setelah file lengkap & terverifikasi; tidak pernah ada file parsial
   yang bisa diunduh.
6. Request dengan `413`/`400` tidak menyisakan file di storage.
7. Tiap upload menghasilkan `id` baru yang unik; tidak ada overwrite.

## 8. Alur keputusan untuk agen

Upload file `F` dengan nama `N`:

1. `size = ukuran F dalam byte` (jika mudah didapat).
2. Jika `size > max_upload` (cek `/healthz.max_upload`, default 26214400) → jangan upload; laporkan.
3. Kirim: `POST <BASE>/upload`, `Content-Type: multipart/form-data`, part name `file`,
   filename `N`, plus header `X-API-Key` jika punya key, plus `X-File-Size: size` jika `size`
   diketahui.
   - Alternatif lebih sederhana untuk file di disk: raw body
     `POST <BASE>/upload?name=<N>` + `--data-binary @F` (ukurannya otomatis).
4. Tangani status:
   - `201` → parse JSON; simpan `url`, `path`, `expires_at`, `expires_in_seconds`.
   - `429` → tidur sesuai `Retry-After`, ulangi (maks beberapa kali).
   - `401` → perbaiki key; jangan ulangi mentah-mentah.
   - `400` / `413` → jangan ulangi; perbaiki request/file.
   - `5xx` / error jaringan → retry terbatas dengan backoff.
5. Bagikan `url` (atau `<BASE> + path` jika ingin melewati CDN).
6. Untuk mengunduh: `GET url` (atau `<BASE> + path`); `Range` boleh untuk resume.

## 9. Contoh request/response kanonik

### multipart + API key + hint

```http
POST /upload HTTP/1.1
Host: localhost:8080
X-API-Key: rahasia
X-File-Size: 12345
Content-Type: multipart/form-data; boundary=----b

------b
Content-Disposition: form-data; name="file"; filename="foto.jpg"
Content-Type: image/jpeg

<12345 byte>
------b--
```

```sh
curl -sS -H "X-API-Key: $TEMPFILE_API_KEY" -H "X-File-Size: $(stat -c%s foto.jpg)" \
     -F "file=@foto.jpg" "$TEMPFILE_URL/upload"
```

### raw body

```sh
curl -sS -H "X-API-Key: $TEMPFILE_API_KEY" \
     --data-binary @foto.jpg "$TEMPFILE_URL/upload?name=foto.jpg"
```

### download

```sh
curl -sS -D - -o /dev/null "$URL"      # lihat header (200, attachment, Accept-Ranges)
curl -sS -OJ "$URL"                    # simpan dengan nama dari Content-Disposition
curl -sS -C - -O "$URL"                # resume
curl -sS -r 0-99 "$URL" -o head.bin    # 100 byte pertama (206)
```

### script upload yang aman (bash + jq)

```sh
tf_upload() { # $1 = path file; stdout = URL download
  local f="$1" size
  size=$(stat -c%s "$f" 2>/dev/null || stat -f%z "$f")
  curl -fsS --retry 3 --retry-delay 2 \
    -H "X-API-Key: ${TEMPFILE_API_KEY:-}" \
    -H "X-File-Size: $size" \
    -F "file=@$f" \
    "${TEMPFILE_URL:-http://localhost:8080}/upload" | jq -r .url
}
```

Catatan: `-H "X-API-Key: "` (kosong) aman saat server tanpa API key. `curl -f` membuat status
≥ 400 menjadi exit code non-zero; body error tetap bisa dibaca tanpa `-f`.

### TypeScript (tipe respons)

```ts
type UploadResponse = {
  id: string;                 // 12 chars [A-Za-z0-9_-]
  name: string;               // sanitized filename
  size: number;               // bytes
  url: string;                // absolute direct-download URL (CDN if configured)
  path: string;               // "/f/<id>/<url-encoded name>"
  expires_at: string;         // RFC 3339 UTC
  expires_in_seconds: number; // remaining seconds
};
type ErrorResponse = { error: string };
```

## 10. Kesalahan umum yang harus dihindari agen

| Jangan | Lakukan |
| --- | --- |
| Mengirim multipart dengan field bernama `file[]`, `upload`, atau `data` | Field harus persis `file` |
| Menebak URL download dari `id` + nama file | Pakai `url` atau `path` dari respons |
| Menganggap `name` di URL harus sama dengan nama asli | `name` di URL kosmetik; server pakai `id` |
| Mengirim API key saat download | Download tidak butuh key (tetap boleh, diabaikan) |
| Retry `400`/`413`/`404` | Tidak akan berhasil; perbaiki input atau minta link baru |
| Retry `401` berkali-kali | Bisa menghabiskan rate limit; perbaiki key dulu |
| Retry `429` langsung | Tunggu `Retry-After` detik |
| Menganggap file ada selamanya | Cek `expires_at`; default 1 jam |
| Menganggap `url` selalu menunjuk ke `<BASE>` | Jika `TEMPFILE_CDN_URL` diset, `url` ke CDN; `path` selalu lokal |
| Mengandalkan `413` selalu setelah membaca body | Jika hint `X-File-Size`/`?size=` dikirim dan > batas, server menolak sebelum membaca body |
| Mengandalkan error router berupa JSON | `404` path tak dikenal / `405` method salah = teks biasa |

## 11. Verifikasi cepat server

```sh
curl -sS "$TEMPFILE_URL/healthz" | jq '{status, max_upload, ttl, files, disk_free_bytes}'
```

Jika `status == "ok"` dan `max_upload` terbaca, server siap menerima upload.
