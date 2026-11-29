# LyraGate

LyraGate adalah gateway HTTP kompatibel OpenAI (`/v1/models`, `/v1/chat/completions`, `/health`) yang ditulis dalam bahasa Go untuk meneruskan permintaan ke Google Cloud Code API menggunakan token OAuth milik sendiri.

## Fitur Keselamatan dan Operasi

- **Pacing & Dedup:** Gerbang per akun/family (antrean terbatas, interval jeda, batas RPM, dan dedup guard 429-only dengan hash kanonis).
- **Gerbang Kuota:** Pemantauan kuota dua bucket (5 jam dan mingguan) secara adaptif on-demand, batas henti 10% dan peringatan 25%, serta pemulihan otomatis family `unavailable` lewat preflight.
- **Seamless Switch (opsional):** Pengalihan atomik dari akun `active` yang kehabisan kuota (`QUOTA_EXHAUSTED` atau terdeteksi preflight) ke akun `standby` sehat dengan kuota > 25% (aktif bila `AG_GATEWAY_SEAMLESS_SWITCH=1`), disertai dwell switch-back 1 jam.
- **Kunci Model per Akun:** Membaca entri `-disabled` dari respons `fetchAvailableModels` per akun, menyimpannya persisten di store, dan menolak model terkunci secara lokal sebelum memanggil upstream.
- **Store Terenkripsi & Stop State:** Penyimpanan AES-256-GCM dengan penulisan atomik, mode terkunci hanya-baca bila kunci tidak valid, breaker dua lapis, global pause, dan kill switch.
- **Panel Admin Lokal:** Antarmuka web ter-embed (`go:embed`, HTMX lokal) di `/admin` dan `/login` dengan sesi `HttpOnly; SameSite=Strict`, proteksi CSRF, pembatasan laju login, serta pengelolaan akun dan peran.

## Cara Build

```bash
go build -o lyragate .
```

## Cara Menjalankan

Siapkan direktori state beserta kunci enkripsi 32-byte (`store.key` lewat systemd `CREDENTIALS_DIRECTORY` atau variabel lingkungan), kata sandi admin, dan API key gateway:

```bash
# Contoh inisialisasi kata sandi admin dan token API admin
AG_GATEWAY_STATE_DIR=/var/lib/lyragate ./lyragate set-password
AG_GATEWAY_STATE_DIR=/var/lib/lyragate ./lyragate set-admin-token

# Menjalankan gateway
AG_GATEWAY_LISTEN=127.0.0.1:8790 \
AG_GATEWAY_STATE_DIR=/var/lib/lyragate \
AG_GATEWAY_API_KEY="ganti-dengan-kunci-anda" \
AG_GATEWAY_SEAMLESS_SWITCH=0 \
./lyragate
```

Variabel lingkungan utama lainnya:
- `AG_GATEWAY_API_KEY_HASH`: hash SHA-256 hex (64 karakter) sebagai pengganti `AG_GATEWAY_API_KEY`.
- `AG_GATEWAY_OAUTH_CLIENT_ID` dan `AG_GATEWAY_OAUTH_CLIENT_SECRET`: kredensial OAuth untuk alur onboarding akun dari panel admin.

Contoh ringkas unit systemd:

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

## Dokumentasi

- Peta modul: [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)
- Desain sistem final: [docs/FINAL-ag-gateway-v3-design-2026-11-27.md](docs/FINAL-ag-gateway-v3-design-2026-11-27.md)
- Format store terenkripsi: [docs/store.md](docs/store.md)
