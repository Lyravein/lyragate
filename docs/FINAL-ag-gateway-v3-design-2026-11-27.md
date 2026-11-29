# Desain Aegis (penerus ag-gateway, Go)

Status: revisi 4 (final), 2026-11-27, dinyatakan layak diimplementasikan oleh reviewer; koreksi redaksi dedup dan catatan implementasi dari review revisi 4 dilipat di hari yang sama (lihat files/aegis-claude-review-adjudication-2026-11-27.md). Ditulis oleh Denia.
Nama produk: **Aegis** (dipilih Finn, 2026-11-27). Aegis adalah generasi ketiga dari garis ag-gateway (v1 dan v2 sudah diarsipkan); penomoran rilis Aegis mulai dari 1.0.0. Sebutan "v3" di dokumen ini merujuk generasi, bukan nama.
Dokumen ini adalah dasar implementasi v3. Ia menggantikan jalur perbaikan v2, bukan spec v2 itu sendiri: angka perilaku yang terkunci di spec v2 (868 baris, terverifikasi) dirujuk dan dibawa, tidak diturunkan ulang dari nol.
Reviewer diminta menyerang terutama butir-butir di Lampiran B.

## 0. Posisi, tujuan, dan catatan kejujuran

- v3 adalah pembangunan ulang penuh ag-gateway dalam satu binary Go. v2 (Python, sudah terpasang dan berjalan di lyravein-sv 127.0.0.1:8788) TIDAK disentuh selama v3 dibangun; v2 tetap menjadi cadangan yang hidup sampai v3 lulus gerbangnya sendiri dan Finn menyetujui cutover.
- Tujuan utama, berurutan: (1) keamanan akun, (2) kematangan perilaku dan operasional, (3) kenyamanan pemakaian. Fitur baru tidak pernah mengalahkan dua tujuan pertama.
- Kejujuran yang sama seperti spec v2 berlaku penuh: API internal Cloud Code tidak didokumentasikan untuk pihak ketiga dan dapat berubah sewaktu-waktu. Memakai token OAuth klien resmi dari perangkat lunak lain adalah wilayah abu-abu ketentuan layanan Google; tidak ada teknik, stack, atau pacing yang menghilangkan risiko penindakan akun. Yang bisa dilakukan desain ini hanyalah berperilaku se-konservatif dan se-setia mungkin pada klien resmi, berhenti dengan jelas saat upstream memberi sinyal bahaya, dan tidak pernah menyembunyikan risikonya dari Finn.
- Risiko akun ditentukan perilaku, bukan stack. Stack dipilih untuk kematangan operasional: satu binary, dependensi minimal, memori kecil, dan deploy yang tidak bisa merusak server bersama.

## 1. Prinsip desain

1. Satu pemilik state. Satu proses memiliki store, state berhenti, kuota, dan peran akun. Tidak ada proses kedua yang menulis state yang sama.
2. Angka terverifikasi tidak ditemukan ulang. Semua ambang perilaku dari spec v2 yang sudah lulus uji (Bagian 6) adalah persyaratan v3 sejak hari pertama. Penyimpangan hanya boleh lewat daftar tercatat di Lampiran A.
3. Stdlib lebih dulu. Dependensi eksternal hanya yang tercantum di daftar izin Bagian 2; setiap penambahan butuh alasan tertulis di dokumen ini.
4. Modular mengikuti pola rumah Finn: satu tanggung jawab per paket, target file di bawah kurang lebih 500 baris, `docs/ARCHITECTURE.md` satu baris per modul.
5. Rahasia tidak pernah muncul di log, pesan error, halaman admin (selalu ter-mask), atau output tes. Ini diuji, bukan dijanjikan.
6. Berhenti itu fitur. Setiap sinyal bahaya upstream punya state berhenti yang jelas, manual, dan terlihat di admin.

## 2. Stack dan batas dependensi

- Bahasa: Go, versi stabil terbaru pada saat implementasi dimulai. `CGO_ENABLED=0`, target `linux/amd64`, satu binary statis.
- Build hanya di VM Denia: `go vet`, `go test -race`, dan `govulncheck` harus hijau sebelum binary dikirim. Server tidak pernah menjalankan build, install dependensi, atau toolchain apa pun untuk gateway ini.
- Inti hanya stdlib: `net/http` (server dan klien, routing pola Go 1.22+), `html/template`, `crypto/aes` + `crypto/cipher` (AES-256-GCM), `crypto/rand`, `log/slog`, `embed`, `context`, `sync`, `encoding/json`.
- Daftar izin dependensi eksternal, seluruhnya: `golang.org/x/crypto` (argon2id untuk hash kata sandi admin). Penukaran code OAuth dan refresh token ditulis dengan stdlib (`net/http` + form encoding), jadi `golang.org/x/oauth2` tidak dipakai.
- Lapisan web: template server-rendered + HTMX yang di-vendor sebagai satu file statis di repo (bukan CDN, bukan dependensi Go) + CSS tulis tangan. Semua aset masuk binary lewat `go:embed`. Tidak ada Node, npm, bundler, atau langkah build frontend dalam bentuk apa pun.
- Dilarang: framework web, ORM, SQLite dan database tertanam lain, SPA, antrean eksternal, serta pustaka utilitas serbaguna. Skala sistem ini (belasan akun, satu operator) tidak membenarkan satu pun dari itu.
- Penyimpanan: file terenkripsi dengan penulisan atomik (Bagian 4), bukan database.

## 3. Peta modul

Satu paket per tanggung jawab. Nama paket Go, tanggung jawab satu baris; daftar ini menjadi isi `docs/ARCHITECTURE.md`.

1. `main`: perakitan dependensi, lifecycle proses, graceful shutdown.
2. `config`: konstanta terkunci, env, flag default-off untuk panggilan live.
3. `gwlog`: penyiapan `log/slog`, redaksi rahasia, log aktivitas persisten terbatas.
4. `store`: enkripsi AES-256-GCM, penulisan atomik, kunci dari kredensial systemd atau env terpisah.
5. `accounts`: model akun, state machine akun, registry, peran per family, peta aktif per family.
6. `validate`: validasi dua langkah loadCodeAssist lalu onboardUser (Bagian 5).
7. `oauth`: alur otorisasi tempel-callback (Bagian 5).
8. `refresher`: satu-satunya penyegar token, bersifat lazy (hanya saat panggilan akan dikirim dan token kedaluwarsa atau sisa di bawah 5 menit).
9. `upstream`: klien Cloud Code (host, header, envelope transport), klasifikasi error upstream.
10. `translate`: terjemahan request/respons OpenAI ke format internal dan sebaliknya, aturan stream.
11. `variants`: varian thinking sebagai model id dan precedence reasoning_effort.
12. `catalog`: katalog model dinamis dari fetchAvailableModels, klasifikasi dan entitlement per model.
13. `quota`: polling kuota adaptif, fraction per family, cooldown exhaust.
14. `pacing`: gerbang per akun (in-flight, interval, token bucket, antrean) dan dedup guard.
15. `stops`: tiga state berhenti (park, global pause, kill switch) dan ambang pemicunya.
16. `breaker`: circuit breaker loop agen dua lapis, transport breaker, ModelHealth per model.
17. `pipeline`: orkestrasi satu request dari routes ke upstream dan kembali.
18. `server`: HTTP server, middleware (auth klien, validasi Host/Origin, batas ukuran), lifecycle SSE.
19. `routes`: endpoint `/v1/*` dan `/health`; routes tidak memanggil upstream langsung.
20. `admin`: logika aksi admin (onboard, probe, park/unpark, resume, switch, log aktivitas).
21. `adminui`: template HTML, CSS, aset HTMX ter-embed; tidak ada logika bisnis.
22. `health`: payload status kaya tetapi bebas rahasia.
23. `mockupstream`: server upstream tiruan yang bisa diskrip, hanya untuk tes.
24. `clienttest`: harness peluncur gateway + mock untuk uji integrasi klien nyata, hanya untuk tes dan pengembangan.

## 4. Akun dan penyimpanan

- Store adalah satu file JSON terenkripsi AES-256-GCM. Kunci dibaca dari `LoadCredential=` systemd atau env yang file-nya terpisah dari file data; kunci tidak pernah ditulis ke disk bersama data dan tidak pernah di-log. Setiap penulisan bersifat atomik: tulis file sementara, fsync, rename. Izin file 600, direktori state 700.
- Field akun: `id`, `label`, `access_token`, `refresh_token`, `expires_at`, `project_id`, `tier`, `state`, `state_msg`, `validation_url` (disimpan untuk ditampilkan ke Finn di admin, tidak pernah masuk log), kuota per family, peran per family, bench per model, `stored_at`, `last_probe_at`, penghitung pemakaian harian.
- State machine akun mengikuti v2, dengan satu state baru dari review. Transisi hanya lewat state machine, tidak ada penulisan state ad hoc dari routes atau admin.

| State | Arti | Transisi utama |
|---|---|---|
| `unknown` | baru tersimpan, belum terbukti melayani | probe lolos ke `healthy`; VALIDATION_REQUIRED atau invalid_grant ke `parked`; tervalidasi tanpa project ke `unprovisioned`; TOS_VIOLATION ke `tos_blocked`; park manual oleh Finn ke `parked` |
| `unprovisioned` | tervalidasi, project belum terprovisioning | probe ulang memperoleh project ke `healthy`; park manual oleh Finn ke `parked`; atau dihapus manual |
| `healthy` | melayani normal | VALIDATION_REQUIRED atau invalid_grant ke `parked`; TOS_VIOLATION ke `tos_blocked`; park manual oleh Finn ke `parked` |
| `parked` | berhenti per akun, dibuka manual | unpark oleh Finn plus probe lolos ke `healthy` |
| `tos_blocked` | kena TOS_VIOLATION, terminal | tidak ada transisi keluar; akun hanya bisa dihapus |

  Cooldown kuota adalah overlay per family di atas `healthy`: masuk otomatis di bawah cutoff Bagian 6 dan keluar otomatis saat family pulih atau reset.
- State berhenti (park per akun, global pause, kill switch) ditulis ke store secara sinkron saat transisi terjadi, sebelum respons error dikirim ke klien, dan **bertahan sesudah restart atau crash**: gateway yang bangun dengan kill switch tertutup tetap tertutup. Dari breaker loop agen, yang dipersist hanya flag trip-nya (lapis, waktu, alasan); penghitungnya hanya di memori. Dedup guard juga hanya di memori. Keputusan ini disengaja dan diuji (Bagian 10).
- Cadangan store: sebelum setiap cutover dan sebelum migrasi format, salinan store lama disimpan terenkripsi dengan nama berversi. Format store membawa nomor versi; binary menolak format yang lebih baru dari yang ia kenal.
- Prosedur kunci: dekripsi yang gagal berarti gagal tertutup (gateway menolak melayani dan melapor, tidak pernah memulai dari store kosong). Header store membawa sidik kunci agar ketidakcocokan kunci terdeteksi sebagai error kunci, bukan data korup. Finn menyimpan cadangan kunci secara offline. Kehilangan kunci berarti mencabut grant semua akun di myaccount.google.com/permissions lalu onboard ulang; tidak ada jalur pemulihan lain. Bila store tidak bisa dibaca atau didekripsi saat startup, proses tetap hidup dalam mode terkunci: health melaporkan error kunci dan admin tetap melayani dalam mode hanya-baca (tidak ada aksi tulis apa pun, termasuk tambah akun), semua request `/v1/*` ditolak lokal dengan 503, dan gateway tidak pernah membuat store kosong atau menimpa file lama. Enkripsi store melindungi salinan dan cadangan file, bukan kompromi pada uid yang sama, karena file env dan store dimiliki user yang sama.
- Satu akun hidup di tepat satu gateway. Tidak ada alat konversi store v2 ke Aegis (cipher berbeda, dan akun selalu divalidasi ulang saat onboard); perpindahan akun antar gateway berarti membawa token terkini dari sumber token asal lebih dulu (tempel manual atau consent segar; store v2 terenkripsi dan tidak ada alat dekripsi atau ekspornya, jadi membaca file store bukan jalur yang didukung), lalu menghapus akun dari store sumber dan memastikan refresher sumber tidak me-refresh lagi sesudah titik itu, lalu onboard ke tujuan. Rollback perpindahan memakai refresh token terkini dari store tujuan, bukan salinan basi di sumber.

## 5. Onboarding akun (dirancang sejak awal)

Dua jalur masuk, satu pipa validasi. Keduanya berakhir di `validate` dan aturan simpan yang sama: token yang ditolak tidak pernah disimpan.

### 5.1 Jalur tempel manual

Finn menempel label + access token + refresh token di form admin. Access token dipakai untuk validasi; refresh token dibawa untuk refresher dan bukan bukti apa pun dengan sendirinya.

### 5.2 Jalur OAuth tempel-callback

1. Admin meminta URL otorisasi. Gateway membangkitkan state berisi nonce acak kriptografis (dan penanda mode), lalu menyusun URL: `access_type=offline`, `prompt=consent`, `response_type=code`, `redirect_uri=http://localhost:{port}/oauth-callback`, scope `cloud-platform`, `userinfo.email`, `userinfo.profile`, `cclog`, `experimentsandconfigs`, client id resmi Antigravity.
2. Finn membuka URL itu di browser mana pun, menyetujui, lalu menempel URL callback penuh (atau code-nya) ke admin. Gateway memeriksa state cocok dengan nonce yang belum kedaluwarsa (TTL state 10 menit), belum pernah dipakai, dan diikat ke sesi admin yang memintanya.
3. Gateway menukar code di `https://oauth2.googleapis.com/token` dengan form standar dan `User-Agent: Go-http-client/1.1` (meniru klien resmi berbasis Go), lalu mengambil email akun dari `https://www.googleapis.com/oauth2/v2/userinfo` untuk ditampilkan sebagai label bawaan dan dicocokkan Finn.
4. Token hasil penukaran masuk pipa validasi yang sama dengan jalur manual.

Alur ini tanpa PKCE, dengan alasan yang dicatat agar tidak menjadi pertanyaan berulang: ia adalah alur confidential client yang memakai client secret tertanam, mengikuti kedua implementasi referensi yang dibedah pada 2026-11-27; rincian alur ini belum diverifikasi dari capture klien resmi. Hal yang sama berlaku untuk User-Agent penukaran `Go-http-client/1.1` di butir 3.

Catatan desain yang disadari: jalur ini membuat gateway menjadi pelaku login yang meminjam identitas klien resmi. Itu sebabnya ia dirancang masuk secara eksplisit di v3 (bukan ditambal), nonce dan kedaluwarsa state wajib, dan penyalahgunaan state yang tidak cocok adalah penolakan keras. Keputusan menyalakannya di Fase 1 atau sesudah canary manual adalah keputusan Finn (Bagian 13).

### 5.3 Validasi dua langkah (modul `validate`)

1. Langkah 1: POST `/v1internal:loadCodeAssist` dengan body `{"metadata": {"ideType": "ANTIGRAVITY", "platform": "PLATFORM_UNSPECIFIED", "pluginType": "GEMINI"}}`. Body kosong dilarang; ada tes yang menangkap regresi ini.
   - Penolakan (tidak disimpan): kind AUTH_FAILED, VALIDATION_REQUIRED, TOS_VIOLATION, GENERIC_403, atau TRANSPORT, atau status 0, 401, 403.
   - Pada jawaban yang lolos: ekstrak `project_id` dari `cloudaicompanionProject` (string, atau objek ber-`id`), tier dari `paidTier.id` bila ada selain `currentTier.id`, kredit dari `paidTier.availableCredits`, dan daftar `allowedTiers`.
2. Langkah 2, hanya bila langkah 1 lolos autentikasi tetapi tidak memberi project: POST `/v1internal:onboardUser` dengan `{"tierId": <id pertama allowedTiers, atau tier langkah 1>, "metadata": <metadata yang sama>}`. Operasi ini long-running: polling sampai `done` true, maks 5 kali, jeda 2 detik (konstanta config, bisa disuntikkan kecil oleh tes). Project diambil dari `response.cloudaicompanionProject`.
3. Gagal memperoleh project di langkah 2 BUKAN penolakan: token terbukti autentik. Akun disimpan dengan `project_id` kosong dan `state_msg` yang menyebut persis "tervalidasi, project belum terprovisioning". Akun seperti itu masuk state `unprovisioned` (Bagian 4). Penolakan hanya datang dari langkah 1.
4. Hasil validasi terstruktur (ok, project_id, tier, note) dipakai `_onboard` untuk mengisi akun sebelum persist. Probe berkala sesudah onboarding memakai langkah 1 yang sama. Akun `unprovisioned` punya aksi admin manual "ulangi provisioning" yang menjalankan langkah 2; langkah 2 tidak pernah diulang otomatis.

### 5.4 Aturan operasional akun (tetap, dari v2)

- Akun dibuktikan hidup lebih dulu di klien resmi: email pada header agy cocok dengan yang dimaksud dan `agy -p` menjawab. Akun yang sudah mati tidak akan pernah lolos validasi dan tidak boleh dipaksakan.
- Begitu gateway memegang refresh token sebuah akun, akun itu tidak dipakai lagi di klien resmi. Gateway adalah satu-satunya penyegar; dua penyegar akan saling memutar token dan saling mematikan.
- Akun yang pernah kena penindakan TOS, termasuk seluruh keluarga akun yang tertaut, tidak pernah masuk pool gateway. Banding yang berhasil pun tidak mengubah aturan ini.

## 6. Jalur request dan keamanan akun (dibawa dari v2, angka terkunci)

Seluruh butir di bagian ini adalah persyaratan yang sudah terverifikasi di v2, kecuali penyimpangan sadar yang tercatat di Lampiran A. Implementasi v3 yang menyimpang dari satu pun angka ini di luar daftar itu dianggap cacat.

- Pacing per akun: maks 1 in-flight per akun per family; interval minimum 1,5 detik (diukur dari awal request sebelumnya) + jitter acak 0 sampai 1 detik per akun lintas family; token bucket 20 RPM sustained, burst 30; antrean per akun maks 5, sisanya ditolak lokal dengan error antrean penuh. Interval minimum berlaku untuk semua panggilan upstream per akun, termasuk control plane (probe, katalog, kuota); token bucket dan antrean hanya mengatur jalur generate. Control plane melewati gerbang pacing yang sama dan tidak berjalan bersamaan dengan generate untuk akun yang sama. Waktu tunggu antrean maks 120 detik, sesudah itu request ditolak lokal sebagai retryable dengan Retry-After; request yang context kliennya batal saat masih di antrean dikeluarkan tanpa di-dispatch.
- Retry pada 429: nol. Tidak ada retry upstream untuk error kuota dalam bentuk apa pun.
- Dedup guard (persis spec v2 Bagian 7 butir 2): hanya berlaku untuk request yang baru saja kena 429 upstream. Hash semantik kanonis atas field payload yang berarti; kiriman identik dalam TTL max(60 detik, petunjuk upstream) ditolak lokal sebagai non-retryable. Entri dedup hanya lahir dari hasil 429 atau QUOTA_EXHAUSTED; penanda yang didaftarkan saat dispatch menjadi entri pemblokir hanya bila hasilnya kuota, dan request yang batal sebelum dispatch tidak melahirkan entri apa pun. Hasil 5xx, transport, deadline lokal, dan abort tengah stream tidak melahirkan entri dedup; kiriman ulangnya mengikuti label retryable masing-masing. Aturan umum: Retry-After yang dikirim gateway tidak pernah lebih pendek dari sisa TTL dedup untuk payload itu.
- Refresh token bersifat lazy: ia hanya berjalan saat sebuah panggilan upstream akan dikirim dan access token akun itu sudah kedaluwarsa atau akan kedaluwarsa dalam 5 menit. Tidak ada refresh terjadwal; akun idle tidak menghasilkan panggilan apa pun. Refresh berjalan di luar gerbang pacing (host otorisasi berbeda, bukan trafik kuota akun), tetapi diserialkan per akun terhadap request yang berjalan: request yang mendapati token perlu disegarkan menunggu satu refresh yang sama, tidak memicu refresh paralel. Kegagalan refresh karena invalid_grant memicu park akun itu. Panggilan refresh punya timeout sendiri 10 detik, dan pemeriksaan kesegaran token dilakukan saat dispatch, bukan saat request masuk antrean. Catatan wajar: akun yang idle sangat lama (orde bulan) bisa kena invalid_grant pada refresh pertama dan di-park; itu penuaan grant, bukan sinyal penindakan.
- Circuit breaker loop agen, dua lapis, resume manual: (a) 20 panggilan berurutan tanpa perubahan pesan user terakhir, (b) 35 panggilan per 15 menit bergulir, (c) stagnasi 5 pola pemanggilan tool yang berulang. Cakupan breaker adalah per gateway. "Pesan user" berarti hash isi pesan user terakhir pada request; panggilan yang pesan user terakhirnya berubah mereset penghitung lapis (a). "Berubah" dinilai dari hash pesan user terakhir dan jumlah pesan user; lanjutan agen dari hasil tool tidak mengubah keduanya dan tidak me-reset lapis (a). Dua percakapan yang selang-seling bisa saling me-reset lapis (a); lapis (b) adalah penahan yang tidak tergantung percakapan. Konsekuensi yang diterima sadar: tugas agen sah di atas 20 langkah tool akan men-trip lapis (a), dan selama canary setiap trip menghentikan Fase 1. Token bucket adalah pagar kedua di belakang breaker ini, bukan pengendali utama.
- Transport breaker: kegagalan transport berurutan membuka breaker dengan cooldown bertingkat (mulai 30 detik). ModelHealth per model: 3 kegagalan per model dalam 1 jam mem-bench model itu dari katalog sampai jeda berakhir. Deadline yang dibuat gateway sendiri (byte pertama, total, idle SSE, total stream) adalah abort lokal dengan penghitung terpisah; ia tidak memberi makan transport breaker maupun ModelHealth. Cakupan transport breaker adalah per gateway (kesehatan satu host upstream); cooldown 5xx di butir state berhenti berlaku per akun, sehingga akun lain yang sehat tidak ikut berhenti.
- Tiga state berhenti, semuanya manual untuk dibuka kembali, dan tidak satu pun memicu perpindahan akun:
  - Park per akun: picu VALIDATION_REQUIRED. Error ke klien berbentuk 400. `validation_url` disimpan dan ditampilkan di admin.
  - Global pause: ambang per jenis error: invalid_grant 1 kali berarti park akun yang bersangkutan; kegagalan parse skema 2 kali berurutan atau 3 kali per 5 menit berarti pause; 403 tak dikenal 2 kali per 10 menit, atau 1 kali bila model yang sama baru saja berhasil, berarti pause (definisi di butir klasifikasi 403); 5xx tidak pernah memicu pause. Perlakuan 5xx terpisah: sesudah 3 kegagalan 5xx per 2 menit berlaku cooldown otomatis 2 sampai 5 menit; selama cooldown tidak ada dispatch upstream baru, request ditolak lokal sebagai retryable dengan Retry-After, dan penghitung ambang tetap menghitung kegagalan dari panggilan yang sudah terlanjur berjalan.
  - Kill switch: picu TOS_VIOLATION. Error ke klien berbentuk 400. Hanya Finn yang membuka, dari admin, sesudah meninjau akunnya langsung. Form pembukaan meminta konfirmasi bahwa Finn sudah memeriksa akun yang tertaut keluarga dengan akun pemicu dan mengeluarkannya dari pool (gateway tidak bisa mengetahui ketertautan sendiri); konfirmasi itu tercatat di log aktivitas.
- Cakupan state berhenti, tegas: kill switch berarti nol panggilan keluar dalam bentuk apa pun (generate, control plane, refresh, userinfo) untuk semua akun sampai dibuka Finn. Park berarti nol panggilan keluar untuk akun itu, termasuk refresh. Urutan unpark tegas: unpark, lalu satu refresh terserialkan, lalu probe langkah 1; refresh yang gagal karena invalid_grant memarkir akun lagi seketika tanpa percobaan ulang. Global pause berarti generate dan polling berhenti; refresh lazy tidak terpicu selama pause karena tidak ada dispatch, dan berjalan pada dispatch pertama sesudah resume bila token perlu disegarkan. TOS_VIOLATION juga memasukkan akun pemicu ke state `tos_blocked` (Bagian 4) pada saat yang sama; membuka kill switch tidak mengubah state itu.
- Klasifikasi 403, urutan tegas agar satu kejadian tidak dihitung berlipat: (1) kind yang dikenal dari body didahulukan (VALIDATION_REQUIRED ke park, TOS_VIOLATION ke kill switch, invalid_grant ke park); (1b) model yang sama baru saja sukses (generate sukses pada akun dan model yang sama dalam 15 menit terakhir) berarti langsung 403 tak dikenal dengan ambang 1, yaitu pause seketika, karena sukses baru pada model yang sama meniadakan penjelasan entitlement; aturan ini berasal dari spec v2 Bagian 6 dan jendela 15 menitnya adalah kalibrasi v3; (2) 403 pada jalur generate untuk satu model sementara trafik lain akun itu sehat berarti bench entitlement per model (Bagian 7), dan tidak memberi makan penghitung 403 tak dikenal maupun ModelHealth umum; (3) 403 selebihnya, termasuk di luar jalur generate, masuk penghitung 403 tak dikenal untuk ambang global pause. ModelHealth hanya menghitung kegagalan transport, 5xx, dan parse. "Trafik lain sehat" pada butir (2) berarti ada generate sukses pada model lain dalam 15 menit terakhir; tanpa bukti itu, 403 diperlakukan sebagai 403 tak dikenal. invalid_grant rumah utamanya adalah endpoint token lewat jalur refresher, bukan kind yang diharapkan dari 403 generate; bila kind itu terbaca dari body di jalur mana pun, ia tetap memicu park.
- Rezim kuota per family: family berhenti melayani di bawah 10% remainingFraction; peringatan pada 25%; peringatan lunak admin pada 300 request per akun per hari (bukan batas keras). Polling kuota adaptif: tiap 15 sampai 20 request saat sisa di atas 25%, tiap 5 request saat di bawahnya; cache floor 60 detik; 3 polling gagal berurutan atau data basi 20 sampai 30 menit saat sesi aktif berarti peringatan keras dan family diperlakukan tidak tersedia sampai polling pulih. Probe kuota yang tidak konklusif tidak pernah mengubah state akun. Polling bersifat on-demand, bukan latar: sebelum dispatch generate, bila umur data kuota family itu melewati 5 menit, satu polling dijalankan lebih dulu lewat gerbang pacing, tetap menghormati lantai cache 60 detik. Tidak ada polling saat idle dan tidak ada polling metronom; akun tanpa trafik tidak pernah di-poll. Pengecualian anti-kelaparan: bila gerbang akun sedang sibuk (misalnya stream panjang di family lain), dispatch boleh memakai data kuota yang ada selama umurnya di bawah ambang basi keras 20 menit dan sisa terakhir di atas 25 persen; polling menyusul begitu gerbang kosong. Di bawah 25 persen, polling tetap wajib sebelum dispatch. Polling susulan itu adalah penanda satu kali yang menempel pada aktivitas (dijalankan saat gerbang kosong sesudah aktivitas atau di dispatch berikutnya), bukan loop latar. Penghitung harian memakai hari UTC; waktu reset family mengikuti waktu reset dari payload upstream sendiri.
- Seamless switch, satu-satunya pengecualian perpindahan akun, hanya pada exhaustion, dan **nonaktif secara default sampai keputusan gerbang Fase 2** (Bagian 13 butir 6). Selama nonaktif, exhaustion menghasilkan error kuota dengan Retry-After dan perpindahan akun hanya manual oleh Finn lewat admin. Bila diaktifkan, aturannya: picu hanya dari deklarasi QUOTA_EXHAUSTED upstream atau preflight di bawah cutoff 10%; hanya di batas request, tidak pernah di tengah stream; request pemicu boleh di-dispatch ulang satu kali ke standby hanya bila belum ada konten yang ter-emit; peta akun aktif berlaku per family; switch bersifat sticky, switch-back hanya bila akun asal pulih di atas 25% dan sudah melewati dwell minimum 1 jam; standby yang sah harus di atas 25% dan bersih dari state berhenti; bila aktif dan standby sama-sama habis, klien menerima error kuota dengan Retry-After ke waktu pulih tercepat; setiap switch tercatat di log aktivitas dan terlihat di admin. "Belum ada konten yang ter-emit" berarti belum ada satu byte pun yang di-flush ke klien, termasuk event role dan komentar keepalive; bila keepalive sudah terkirim, dispatch ulang dilarang.
- Error di tengah stream tidak pernah ditutup dengan bersih: gateway mengirim event error SSE lalu memutus stream. Mengirim finish_reason stop atau `[DONE]` untuk stream yang mati adalah cacat kelas satu. Aturan konkretnya: `[DONE]` dan chunk ber-finish_reason hanya dikirim bila finishReason upstream benar-benar diterima dan berhasil diparse. Semua kondisi berikut berarti stream mati: EOF upstream tanpa finishReason, `context.DeadlineExceeded`, `context.Canceled`, error pada reader, dan error parse. Saat stream mati: kirim satu event error SSE, flush, lalu putus koneksi dengan `panic(http.ErrAbortHandler)`; handler SSE dilarang return biasa sesudah header terkirim. Middleware recover wajib meneruskan ulang `http.ErrAbortHandler`, dan panic yang terjadi sesudah header terkirim diubah menjadi abort, bukan respons normal. `http.TimeoutHandler` dan `WriteTimeout` dilarang untuk rute SSE.
- Timeout: request non-stream total 120 detik; byte pertama 20 detik; idle SSE 120 detik. Stream dikecualikan dari total 120 detik dan punya total stream 10 menit (keputusan Finn, 2026-11-27; menyimpang secara sadar dari teks literal spec v2, karena dengan total 120 detik idle 120 detik tidak akan pernah terpicu lebih dulu). Pembatalan dari klien membatalkan panggilan upstream (context). Waktu antrean di gerbang pacing tidak dihitung ke dalam timeout mana pun; semua jam mulai saat dispatch ke upstream, dan idle SSE adalah jam terpisah sejak byte terakhir.
- Envelope generate: `{"project": <project_id akun>, "requestId": <ter-generate>, "request": {"contents": [...], "sessionId": <per percakapan>, ...}, "userAgent": "antigravity"}`. Header User-Agent transport adalah `antigravity/hub/2.24.0 darwin/arm64` (nilai terverifikasi v2, ditulis eksplisit di sini). Host upstream adalah `daily-cloudcode-pa.googleapis.com` tanpa urutan fallback; host sandbox dan prod yang dikenal dari implementasi referensi tidak dipakai. Nilai UA adalah config, bukan konstanta abadi: ceklis operasional berkala membandingkannya dengan versi klien Antigravity yang terpasang, karena UA versi usang yang dipatok berbulan-bulan adalah sidik jari tersendiri. sessionId per percakapan: baru sesudah idle 30 sampai 60 menit atau reset terdeteksi; sessionId berbeda konsep dari pematokan akun global.
- Endpoint telemetri klien resmi (`recordCodeAssistMetrics`, `recordTrajectoryAnalytics`) tidak dikirim. Ini perbedaan yang disadari dari klien resmi dan dicatat apa adanya; meniru telemetri tidak masuk cakupan v3.
- Fase pertama hanya teks dan tools. Request berkonten gambar ditolak eksplisit dengan 400. `thoughtSignature` dari upstream dibuang, tidak diteruskan ke klien.

## 7. Katalog model dinamis dan varian thinking

- Katalog selalu berasal dari `fetchAvailableModels` upstream per akun aktif; tidak ada daftar model hardcoded dan tidak ada penolakan 404 berbasis daftar lokal. Katalog di-cache dengan TTL 6 jam dan diambil secara lazy (Bagian 8), bukan saat startup. Cache katalog dipersist di store, jadi `/v1/models` menjawab dari cache tersimpan segera sesudah restart; pengambilan lazy yang terpicu dari endpoint ini tunduk pada gerbang pacing dan pemeriksaan state berhenti, dan dalam mode terkunci atau kill switch endpoint ini hanya menyajikan cache tanpa panggilan upstream. Model diklasifikasikan active, new, atau expired mengikuti perubahan upstream.
- Entitlement bersifat per model, bukan global: pelajaran dari kasus Argon di v2 adalah flag ringkasan kuota bisa false negative, jadi model tidak dikeluarkan dari katalog hanya karena flag ringkasan. Model di-bench hanya oleh bukti generate: 403 pertama pada jalur generate untuk model itu mem-bench model tersebut (24 jam atau sampai dibuka manual), bukan akunnya dan bukan seluruh family-nya.
- Varian thinking diekspos sebagai model id di katalog, hanya level yang benar-benar didukung model upstream-nya. Precedence resolusi level: (1) `reasoning_effort` di body, (2) sufiks varian pada model id, (3) default medium. Pemenang dan sumbernya dicatat di log aktivitas.
- Gateway menerbitkan metadata rekomendasi konteks dan output maksimum per model di `/v1/models`; klien (Copilot, OpenCode, OmniRoute) mendaftarkan angka itu di konfigurasi mereka masing-masing. Angka resmi per model berasal dari pengukuran Fase 1 (Bagian 11), bukan dari tebakan.

## 8. Admin web dan health

- Admin disajikan gateway sendiri di 127.0.0.1, tidak pernah di-bind ke alamat lain. Validasi Host dan Origin pada semua request admin.
- Login: kata sandi ditetapkan Finn lewat subcommand CLI di server (`aegis set-password`), bukan lewat form web, agar tidak ada jendela perebutan kata sandi pada run pertama; kata sandi tidak lewat chat dan tidak disimpan polos, hash argon2id dari `golang.org/x/crypto`, disimpan di file terpisah `admin.hash` (izin 600) yang hanya ditulis CLI dan dibaca service pada setiap percobaan login dan setiap pemeriksaan token header, jadi pergantian berlaku tanpa restart; CLI tidak pernah menyentuh store terenkripsi. File yang sama menyimpan hash token header admin untuk akses skrip (dibangkitkan lewat `aegis set-admin-token`), yang dibandingkan secara constant-time dan tunduk pada validasi Host serta bind localhost yang sama; rotasinya adalah pembangkitan ulang lewat CLI. Penulisan `admin.hash` selalu atomik (file sementara lalu rename), dan `set-password` serta `set-admin-token` masing-masing mempertahankan hash yang lain. Pembatasan laju percobaan gagal berlaku juga untuk token header, bukan hanya login kata sandi. Sesi memakai cookie `HttpOnly; SameSite=Strict; Path=/` dan setiap form membawa token CSRF yang diverifikasi server. Jalur header token dipertahankan untuk akses non-browser (skrip Denia). Logout menghapus sesi. Percobaan login gagal dibatasi laju dan tercatat.
- Semua aksi admin berjalan tanpa reload halaman lewat HTMX dan menampilkan hasil sebagai banner di halaman (sukses atau error dengan alasan yang bisa dibaca manusia), dengan daftar akun dan status yang dimuat ulang sebagian. Nilai token selalu ter-mask; yang tampil hanya label, email, state, kuota, dan `project_id`.
- Aksi admin minimum: tambah akun (manual dan OAuth), probe per akun, tetapkan peran aktif/standby per family, paksa switch manual, park dan unpark, resume global pause, buka kill switch, reset breaker, lihat log aktivitas, dan uji paksa state berhenti untuk keperluan pengujian tampilan (ditandai jelas sebagai uji).
- `/health` kaya tetapi bebas rahasia: status, versi build, uptime, jumlah model, state breaker, ringkasan akun per state, state berhenti, dan umur data kuota. Admin selalu membaca cache beserta umur datanya dan menampilkan bucket kuota yang belum mulai secara jujur sebagai belum ada data.
- Autentikasi klien `/v1/*`: API key dibangkitkan saat pemasangan, disimpan sebagai hash di konfigurasi server (file env 600), dan dikirim klien sebagai header Bearer. Rotasi berarti membangkitkan key baru dan menggantinya di klien serta di OmniRoute; key lama langsung tidak berlaku.
- Batas ukuran: body `/v1/*` maks 10 MB, form admin maks 64 KB; request di atas batas ditolak lokal sebelum menyentuh upstream.
- Logging terstruktur JSON lewat `log/slog`. Log aktivitas persisten dibatasi maks 5 MB atau 30 hari, yang lebih dulu tercapai. Startup hanya membaca store dan tidak pernah menunggu upstream: gateway melayani health dan admin segera. Katalog dan kuota diambil secara lazy saat request pertama ke akun aktif atau lewat pemicu manual di admin, selalu lewat gerbang pacing dan pemeriksaan state berhenti; tidak ada sinkronisasi latar saat startup.

## 9. Deployment dan operasional

- Artefak rilis adalah satu binary bernama versi (misalnya `aegis-1.0.0`) beserta checksum-nya, dibangun dan diuji di VM Denia.
- Di server: direktori `~/aegis/releases/<versi>/` dan symlink `current`. Unit systemd user `aegis.service` menjalankan `current`, dengan `EnvironmentFile` 600 dan state di `StateDirectory`.
- Pagar resource pada unit, wajib: `MemoryMax=150M`, `CPUQuota=50%`, `NoNewPrivileges=yes`, `ProtectSystem=strict`, `ProtectHome=read-only` plus `ReadWritePaths` pada direktori state (pola unit user yang sama dengan yang terverifikasi menjalankan v2), `PrivateTmp=yes`, `Restart=always`. Gateway tidak boleh bisa mengganggu layanan produksi lain di server bersama, termasuk saat ia sendiri rusak. `GOMEMLIMIT` sekitar 120MiB diatur di unit agar GC bekerja sebelum OOM-kill. Karena pagar ini berjalan di unit user, Fase 1 wajib memverifikasi delegasi cgroup-nya benar-benar berlaku (Bagian 11).
- Port: selama pembangunan dan canary, v3 mendengarkan 127.0.0.1:8790 agar tidak mengganggu v2 di 8788. Pengambilalihan 8788 adalah bagian dari cutover fase akhir, bukan kejadian otomatis.
- Rollback: arahkan symlink `current` ke rilis sebelumnya lalu restart unit. Store tidak berubah format di dalam versi mayor yang sama; bila format berubah, migrasi berjalan satu arah dengan cadangan terlebih dulu (Bagian 4).
- Kunci enkripsi store dan kata sandi admin tidak berada di direktori rilis dan tidak ikut tersalin bersama binary. Ketersediaan `LoadCredential` pada unit user diverifikasi di server pada Fase 1; bila tidak tersedia, file env 600 adalah jalur kunci yang dipakai.
- Shutdown bersifat graceful dengan drain terbatas: proses berhenti menerima request baru, stream aktif diberi 30 detik untuk selesai, lalu diputus sebagai abort (bukan penutupan bersih); `TimeoutStopSec` diatur 40 detik. Persistensi state berhenti tidak bergantung pada shutdown, karena penulisannya sinkron saat transisi (Bagian 4).
- Rencana keluar (exit plan), sama seperti v2: hentikan service, cabut akses aplikasi di myaccount.google.com/permissions untuk setiap akun yang pernah masuk, hapus store dan cadangannya.

## 10. Pengujian

- Suite tes Go berjalan di mesin build: unit per modul, tes kontrak terhadap fixture berbentuk spec (dengan keterbatasan yang dicatat: fixture bukan rekaman produksi), tes integrasi rantai penuh melawan `mockupstream`, dan harness `clienttest` untuk skenario klien.
- Skenario wajib, masing-masing dengan bukti hitungan panggilan upstream: sukses, validation (park, jawaban kedua lokal, tepat 1 panggilan generate), tos (kill switch, jawaban kedua lokal), quota (429 + penolakan dedup lokal), stream-break (klien tes membaca raw bytes: koneksi berakhir sebagai error transport, bukan EOF chunked yang valid, dan tidak ada `[DONE]`), loop agen (breaker trip pada ambang Bagian 6), dan onboarding (langkah 1 ber-metadata, langkah 2 onboardUser terpanggil hanya saat perlu, penolakan tidak menyimpan). Ditambah uji restart: picu park, pause, kill switch, dan trip breaker satu per satu, matikan proses dengan SIGKILL, lalu naikkan ulang; gateway bangun dengan state berhenti dan flag trip yang sama, dan request berikutnya dijawab lokal dengan nol panggilan upstream.
- Uji klien nyata melawan mock: OpenCode wajib; Copilot adalah keputusan Finn (di v2 ia me-waive sisi Copilot; v3 mencatat waiver itu sebagai risiko sisa yang diketahui bila diulang: perilaku Copilot terhadap bentuk error park tidak terverifikasi, dengan mitigasi bahwa retry klien terhadap park dijawab lokal dan tidak pernah mencapai upstream).
- Tidak ada tes yang menyentuh jaringan nyata, direktori state produksi, atau kredensial asli. Panggilan live hanya lewat flag default-off di Bagian 11.
- Klaim keadaan disk dalam laporan (jumlah tes, jumlah baris, isi file) wajib disertai urutan perintah yang bisa diulang. Angka laporan diambil dari output perintah, bukan perkiraan.

## 11. Gerbang kematangan dan fase

Setiap fase membutuhkan persetujuan eksplisit Finn yang terpisah. Tidak ada fase yang dimulai karena fase sebelumnya selesai.

- Fase 0, implementasi dan bukti mock: langkah nol, repo diinisialisasi di folder proyek dengan dokumen desain ini dan berkas ajudikasinya tersimpan di `docs/` supaya alasan penyimpangan tidak hilang; lalu seluruh modul Bagian 3, suite Bagian 10 hijau di mesin build (`go vet`, `go test -race`, `govulncheck`), harness skenario lengkap, dan uji klien nyata melawan mock. Nol panggilan live.
- Fase 1, live terbatas dan canary: binary dipasang di server pada port 8790 dengan pagar Bagian 9. Urutan di dalam fase: (a) smoke sidik jari live maks 5 panggilan, (b) pengukuran konteks per model maks 3 panggilan per model dan maks 20 total, keduanya di belakang flag `AG_GATEWAY_ALLOW_LIVE_SMOKE` dan `AG_GATEWAY_ALLOW_LIVE_MEASURE` yang default-off, (c) onboarding akun canary pilihan Finn, (d) canary: akun itu dipakai untuk pekerjaan nyata Finn lewat tunnel, tanpa akun kedua. Lama dwell canary adalah keputusan Finn di gerbang ini; risiko yang dicatat apa adanya: penegakan Google bisa tertunda dan datang bergerombol, sehingga masa tenang yang singkat bukan bukti keamanan jangka panjang. Di dalam fase ini juga wajib: verifikasi pagar unit user (`systemd-analyze --user security aegis` dan membaca `memory.max` dari cgroup unit, untuk membuktikan MemoryMax dan CPUQuota benar-benar berlaku di unit user dan tidak terabaikan diam-diam), dan pengulangan satu skenario stream-break lewat tunnel yang sebenarnya, karena perantara bisa saja merapikan koneksi yang putus.
- Kriteria gagal instan canary: VALIDATION_REQUIRED, TOS_VIOLATION, atau invalid_grant pada akun canary; global pause apa pun; trip breaker loop agen; bench model karena 403 generate pertama; kegagalan parse skema; satu saja 403 tak dikenal (ambang operasi normal di Bagian 6 tetap 2 per 10 menit, canary diperketat); lonjakan 429 yang tidak konsisten dengan sisa kuota yang terlihat; kebocoran rahasia di log atau admin; atau stream mati yang ditutup bersih. Satu kriteria terpicu berarti fase berhenti dan ditinjau Finn sebelum apa pun dilanjutkan. Selama canary, Finn juga memeriksa sinyal ringan secara manual dan berkala: email peringatan dari Google, captcha atau permintaan verifikasi di klien resmi, dan perubahan tier saat probe.
- Fase 2, evaluasi dan standby: penilaian hasil canary; uji seamless switch terkendali hanya bila Finn menyediakan akun kedua; bila tidak ada akun kedua, butir ini ditunda secara eksplisit, bukan dianggap lulus.
- Fase akhir, registrasi OmniRoute: gateway didaftarkan sebagai node OpenAI-compatible dengan satu koneksi apikey lokal dan tanpa failover combo, hanya sesudah perilaku retry OmniRoute terhadap error non-retryable gateway diverifikasi. Cutover port 8788 dan penonaktifan v2 terjadi di fase ini, dengan v2 diarsipkan (kode, unit, state) bukan dihapus.

## 12. Yang ditolak atau ditunda, beserta alasan satu baris

- Rotasi akun otomatis dan retry senyap pada 429/401: risiko akun, bertentangan dengan Bagian 6.
- ProjectId acak untuk akun Pro dan fallback project acak saat akun tidak lolos: penghindaran sidik jari, di luar perilaku klien resmi.
- Self-healing yang membuka state berhenti sendiri: state berhenti v3 manual by design.
- Framework web, SPA, dan build frontend: ongkos permanen tanpa imbalan untuk satu halaman operator.
- SQLite, ORM, dan database tertanam: skala belasan akun; file store terenkripsi cukup dan terverifikasi di v2.
- Split dua bahasa atau dua proses untuk satu gateway: melanggar prinsip satu pemilik state.
- Telemetri tiruan ke endpoint record upstream: perbedaan yang disadari, tidak ditambal dengan pemalsuan.
- Mengirim traffic canary lewat OmniRoute sebelum fase akhir: registrasi adalah fase terakhir, bukan jalan pintas.
- Dukungan gambar di fase pertama: ditunda sebagai keputusan terpisah sesudah teks dan tools stabil.
- Sinkronisasi biaya ke konfigurasi klien: ditunda, gateway bersifat server-side dan tidak menulis konfigurasi klien.

## 13. Keputusan yang masih terbuka (milik Finn)

1. Akun canary: campus (rekomendasi Denia: tanpa paket berbayar, kuota mingguan, radius ledak terkecil) atau echo.
2. Jalur OAuth Bagian 5.2: dinyalakan sejak Fase 1, atau sesudah canary manual terbukti (rekomendasi Denia: sesudah, agar satu-satunya hal baru yang diuji di canary adalah jalur generate, bukan jalur login). Apa pun pilihannya, prasyarat menyalakannya adalah verifikasi capture klien resmi (parameter URL otorisasi, UA penukaran, dan body metadata dibandingkan dengan capture asli), karena rincian Bagian 5.2 saat ini bersumber dari implementasi referensi.
3. Uji klien nyata: OpenCode saja seperti waiver v2, atau Copilot ikut kali ini.
4. Kata sandi admin: **sudah diputuskan**, ditetapkan lewat CLI `aegis set-password` dengan hash di file `admin.hash` terpisah (Bagian 8).
5. Nasib akhir v2 sesudah cutover: diarsipkan (rekomendasi Denia) atau dihapus.
6. **Sudah diputuskan (2026-11-27, usul reviewer Claude yang diterima Finn):** seamless switch otomatis (Bagian 6) nonaktif secara default. Exhaustion menghasilkan error kuota dengan Retry-After dan perpindahan akun dilakukan manual oleh Finn lewat admin. Aktivasi switch otomatis adalah keputusan gerbang Fase 2, diambil dengan risiko yang dicatat di sini: perpindahan akun otomatis pada exhaustion adalah pola yang paling mirip rotasi multi-akun dari seluruh desain ini.
7. **Sudah diputuskan (2026-11-27):** timeout stream dikecualikan dari total 120 detik (total stream 10 menit, Bagian 6). Keputusan hari yang sama soal refresh selama global pause (refresh tetap berjalan) **digugurkan oleh A1**: refresh kini lazy (Lampiran A), jadi selama pause tidak ada trafik dan tidak ada refresh; refresh terjadi pada dispatch pertama sesudah resume bila token perlu disegarkan.

## Lampiran A. Pemetaan v2 ke v3

- Dibawa utuh sebagai persyaratan: seluruh Bagian 6 dokumen ini, state machine akun, rezim kuota, katalog dinamis, varian thinking, bentuk error park/kill 400, aturan admin ter-mask, exit plan.
- Penyimpangan tercatat dari v2 (sadar, dengan alasan di berkas ajudikasi; jangan "diperbaiki" kembali ke angka v2): total stream 10 menit menggantikan total 120 detik untuk stream; refresh token lazy menggantikan refresher proaktif lead 15 menit, agar akun idle senyap total; katalog lazy dengan TTL 6 jam menggantikan sinkronisasi latar saat startup; jendela 15 menit untuk aturan 403 model yang sama; batas tunggu antrean 120 detik; drain shutdown terbatas 30 detik; polling kuota on-demand dengan pemicu umur 5 menit dan pengecualian anti-kelaparan.
- Bukan penyimpangan: cakupan dedup yang hanya sesudah 429 adalah teks spec v2 Bagian 7 butir 2 itu sendiri. Bunyi dedup yang lebih luas pada revisi 2 dan 3 dokumen ini adalah kesalahan redaksi Denia dan sudah ditarik di revisi 4; jangan dihidupkan lagi.
- Baru di v3: stack Go satu binary; validasi dua langkah dan jalur onboardUser; onboarding OAuth tempel-callback; enkripsi AES-256-GCM asli; login kata sandi argon2id + CSRF; pagar MemoryMax pada unit; rilis berversi dengan rollback symlink; build dan uji di VM Denia sebagai satu-satunya jalur rilis; state `tos_blocked`; mode terkunci hanya-baca; file `admin.hash` terpisah untuk hash kata sandi dan token header admin.
- Ditinggalkan bersama v2: runtime Python dan drift versinya, cipher stream HMAC, login token panjang sebagai satu-satunya jalur admin, deploy salin-timpa, dan prompt perbaikan validasi v2 yang belum sempat dijalankan (isinya terserap ke Bagian 5 dokumen ini).

## Lampiran B. Daftar periksa untuk reviewer

Reviewer (manusia atau model lain) diminta menilai secara khusus:

1. Apakah ambang angka Bagian 6 koheren satu sama lain (khususnya hubungan token bucket, interval pacing, ambang breaker 35 per 15 menit, dan polling kuota adaptif), atau ada kombinasi yang bisa saling memicu secara tidak sengaja?
2. Apakah desain sesi OAuth Bagian 5.2 (nonce, kedaluwarsa, satu kali pakai, pemeriksaan state) cukup untuk sebuah gateway yang bind di localhost tetapi diakses lewat tunnel?
3. Apakah model kunci store Bagian 4 (kunci dari kredensial systemd atau env terpisah) proporsional untuk ancaman yang realistis di server bersama, dan apa yang terjadi pada store bila kunci hilang?
4. Apakah ada jalur di mana error tengah stream masih bisa ditutup bersih oleh kombinasi `translate`, `pipeline`, dan `server`?
5. Apakah kriteria gagal instan canary Bagian 11 lengkap untuk sinyal bahaya yang dikenal dari riwayat v2 dan riset 2026-11-26 (VALIDATION_REQUIRED, TOS_VIOLATION, 403 tak dikenal, invalid_grant)?
6. Apakah ada persyaratan v2 yang penting yang hilang dalam pemetaan Lampiran A?
