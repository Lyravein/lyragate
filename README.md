# LyraGate

LyraGate adalah gateway HTTP kompatibel OpenAI (`/v1/models`, `/v1/chat/completions`, `/health`) yang ditulis dalam bahasa Go untuk meneruskan permintaan ke Google Cloud Code API menggunakan token OAuth milik sendiri.

## Fitur Utama

- **Penggabungan Varian Model Otomatis:** Model upstream ber-sufiks level (`-minimal`, `-low`, `-medium`, `-high`, `-xhigh`) otomatis digabung menjadi satu model dasar di `/v1/models` dengan field `thinking_levels`. Klien cukup mengirim `reasoning_effort` untuk memilih varian upstream yang sesuai, sementara ID ber-sufiks langsung tetap didukung.
- **Kontrol Visibilitas Model:** Operator dapat menyembunyikan atau menampilkan kembali model lama di `/v1/models` langsung dari panel admin memakai ID persis maupun pola glob (seperti `gemini-2.5-*` atau `tab_*`), tanpa restart service dan tanpa memblokir pemanggilan langsung ke `/v1/chat/completions`.
- **Pacing & Dedup:** Gerbang per akun/family dengan antrean terbatas, interval jeda ber-jitter, batas RPM, dan dedup guard 429-only berbasis hash kanonis.
- **Gerbang Kuota:** Pemantauan kuota dua bucket (5 jam dan mingguan) secara adaptif on-demand, batas henti 10% dan peringatan 25%, serta pemulihan otomatis family `unavailable` lewat preflight.
- **Seamless Switch (opsional):** Pengalihan atomik dari akun `active` yang kehabisan kuota (`QUOTA_EXHAUSTED` atau terdeteksi preflight) ke akun `standby` sehat dengan kuota > 25% (aktif bila `AG_GATEWAY_SEAMLESS_SWITCH=1`), disertai dwell switch-back 1 jam.
- **Kunci Model per Akun:** Membaca entri `-disabled` dari respons `fetchAvailableModels` per akun, menyimpannya persisten di store, dan menolak model terkunci secara lokal (HTTP 403) sebelum memanggil upstream.
- **Store Terenkripsi & Stop State:** Penyimpanan AES-256-GCM dengan penulisan atomik, mode terkunci hanya-baca bila kunci tidak valid, circuit breaker dua lapis, global pause, dan kill switch.
- **Panel Admin Lokal:** Antarmuka web server-rendered ter-embed (`go:embed`, HTMX lokal, tanpa aset eksternal) di `/admin` dan `/login` dengan sesi `HttpOnly; SameSite=Strict`, proteksi CSRF, pembatasan laju login, serta pengelolaan akun, peran, dan visibilitas model.

## Endpoint

| Endpoint | Metode | Keterangan |
| :--- | :--- | :--- |
| `/v1/models` | `GET` | Daftar model dasar terkelompok yang tidak disembunyikan (Bearer API key). |
| `/v1/chat/completions` | `POST` | Chat completions kompatibel OpenAI, non-stream dan SSE stream (Bearer API key). |
| `/health` | `GET` | Status gateway, akun, breaker, stop state, dan umur data kuota (bebas rahasia). |
| `/login` | `GET`, `POST` | Halaman masuk panel admin. |
| `/admin` | `GET` | Dashboard operasi panel admin (memerlukan sesi admin). |

## Prasyarat & Cara Build

Membutuhkan Go 1.27 atau lebih baru (sesuai `go.mod`).

```bash
go build -o lyragate .
```

## Cara Menjalankan

Siapkan direktori state beserta kunci enkripsi 32-byte (`store.key` lewat systemd `CREDENTIALS_DIRECTORY` atau env `AG_GATEWAY_STORE_KEY`), kata sandi admin, dan API key gateway:

```bash
# Contoh membuat kunci store 32-byte (simpan aman dengan izin 600)
openssl rand -base64 32 > /etc/lyragate/store.key
chmod 600 /etc/lyragate/store.key

# Inisialisasi kata sandi admin dan token API admin
AG_GATEWAY_STATE_DIR=/var/lib/lyragate ./lyragate set-password
AG_GATEWAY_STATE_DIR=/var/lib/lyragate ./lyragate set-admin-token

# Menjalankan gateway
AG_GATEWAY_LISTEN=127.0.0.1:8790 \
AG_GATEWAY_STATE_DIR=/var/lib/lyragate \
AG_GATEWAY_STORE_KEY="$(cat /etc/lyragate/store.key)" \
AG_GATEWAY_API_KEY="ganti-dengan-kunci-anda" \
AG_GATEWAY_SEAMLESS_SWITCH=0 \
./lyragate
```

### Variabel Lingkungan Utama

| Variabel | Keterangan |
| :--- | :--- |
| `AG_GATEWAY_LISTEN` | Alamat listen khusus loopback (contoh: `127.0.0.1:8790`). |
| `AG_GATEWAY_STATE_DIR` | Direktori penyimpanan `store.enc`, `admin.hash`, dan log aktivitas. |
| `AG_GATEWAY_STORE_KEY` | Kunci enkripsi store 32-byte (base64/hex), opsional bila memakai `CREDENTIALS_DIRECTORY/store.key`. |
| `AG_GATEWAY_API_KEY` | API key Bearer untuk `/v1/*`. |
| `AG_GATEWAY_API_KEY_HASH` | Hash SHA-256 hex (64 karakter) sebagai pengganti `AG_GATEWAY_API_KEY`. |
| `AG_GATEWAY_SEAMLESS_SWITCH` | Aktifkan seamless switch (`1` atau `true`; default `0`). |
| `AG_GATEWAY_OAUTH_CLIENT_ID` | Client ID OAuth untuk onboarding akun dari panel admin. |
| `AG_GATEWAY_OAUTH_CLIENT_SECRET` | Client Secret OAuth untuk onboarding akun dari panel admin. |

### Contoh Unit systemd

```ini
[Unit]
Description=LyraGate Gateway
After=network-online.target

[Service]
Type=simple
StateDirectory=lyragate
LoadCredential=store.key:/etc/lyragate/store.key
Environment=AG_GATEWAY_LISTEN=127.0.0.1:8790
Environment=AG_GATEWAY_API_KEY_HASH=<sha256-hex>
Environment=AG_GATEWAY_SEAMLESS_SWITCH=0
ExecStart=/usr/local/bin/lyragate
Restart=on-failure

[Install]
WantedBy=multi-user.target
```

## Contoh Pemakaian API

```bash
# Daftar model terkelompok
curl -s http://127.0.0.1:8790/v1/models \
  -H "Authorization: Bearer ganti-dengan-kunci-anda"

# Memanggil model dengan reasoning_effort
curl -s http://127.0.0.1:8790/v1/chat/completions \
  -H "Authorization: Bearer ganti-dengan-kunci-anda" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gemini-4-hydrogen",
    "reasoning_effort": "low",
    "messages": [{"role": "user", "content": "Halo"}]
  }'
```

## Dokumentasi

- Peta modul: [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)
- Desain sistem final: [docs/FINAL-ag-gateway-v3-design-2026-11-27.md](docs/FINAL-ag-gateway-v3-design-2026-11-27.md)
- Format store terenkripsi: [docs/store.md](docs/store.md)

## Lisensi

Dirilis di bawah lisensi [MIT](LICENSE).
