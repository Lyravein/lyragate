# Prompt Putaran 15: Poles Serius Panel Admin di Tumpukan Sekarang (Tampilan Saja)

Konteks: LyraGate (Go, repo lyragate di laptop Finn), basis HEAD saat ini (rillis berjalan 1.1.4). Keputusan Finn 2026-11-28 malam: panel admin TIDAK jadi memakai React; kekurangan rasa "kosongan" dikejar dengan poles visual serius di tumpukan sekarang (server-rendered html/template + HTMX + satu file CSS tulisan tangan). Tugas ini murni tampilan, sama seperti Putaran 12 dan 13.

Aturan main tetap: jangan ubah isi docs/FINAL-ag-gateway-v3-design-2026-11-27.md dan docs/aegis-claude-review-adjudication-2026-11-27.md; jangan ubah go.mod/go.sum; jangan pakai em-dash atau en-dash di file apa pun.

## Batas keras kontrak (sama seperti jilid 1 dan 2, tidak dilonggarkan)

- Seluruh endpoint, URL, metode, nama field form, nilai kirim, csrf_token, atribut hx-post/hx-target/hx-swap, perilaku sesi, dan logika handler TIDAK berubah. Tipe kontrol boleh berubah hanya bila nama dan nilai kirimnya identik.
- Paket pipeline, quota, accounts, stops, breaker, upstream, translate, store, catalog, dan routes tidak disentuh. main.go tidak disentuh.
- Yang boleh berubah: internal/adminui (CSS, template, proyeksi tampilan di ui.go), proyeksi tampilan di internal/admin/admin.go, dan uji render/proyeksi terkait.
- Tidak ada aset eksternal, tidak ada framework JS, tidak ada panggilan jaringan baru. JavaScript khusus tetap dilarang; semua gerak dan keadaan visual murni CSS dan HTMX. Cincin kuota dirender sebagai SVG inline yang nilainya dihitung di sisi server (proyeksi), bukan JavaScript.
- File htmx.min.js tidak berubah.

## Sasaran poles (yang membuat jilid 2 masih terasa kosongan)

1. Tipografi berani: skala tipe yang jelas (judul halaman lebih besar dan tegas, label kecil berhuruf kapital dengan letter-spacing), kontras bobot font, dan hierarki yang terasa dalam 2 detik pertama.
2. Cincin kuota SVG per akun per family menggantikan atau mendampingi bilah: dua cincin kecil (5 jam dan mingguan) dengan persen di tengah, warna berubah hijau ke kuning di bawah 25% dan merah saat exhausted, meniru keterbacaan panel kuota aplikasi Antigravity. Nilai persen dan offset cincin dihitung di proyeksi Go, bukan di template mentah.
3. Gerak mikro murni CSS: transisi hover dan fokus yang halus, denyut titik status hidup, animasi masuk kartu (fade/slide pendek), dan indikator loading HTMX (kelas htmx-indicator) berupa shimmer pada kartu yang sedang diperbarui. Hormati prefers-reduced-motion: semua animasi mati bila pengguna memintanya.
4. Halaman login ikut dipoles: kartu terpusat, latar gradasi halus satu aksen, fokus input yang jelas. Kontrak form login tidak berubah sama sekali.
5. Kepadatan yang enak: widget ringkasan atas diberi aksen gradasi tipis dan angka besar, log aktivitas lebih terbaca (waktu mono, titik level, pemisah halus), chip model dan chip peran dipertahankan dari jilid 2 dengan polish transisi.
6. Mode gelap tetap yang utama dan paling serius; mode terang lewat prefers-color-scheme mengikuti. Satu warna aksen, skala jarak 4/8/12/16/24, radius konsisten. File CSS boleh tumbuh sampai sekitar 800 baris.

## Uji yang wajib menyertai

- Uji render/proyeksi membuktikan: nilai persen dan offset cincin SVG benar untuk contoh fraksi kuota (penuh, di bawah 25%, exhausted), widget ringkasan tetap benar, dan kontrak form (endpoint, nama field, nilai kirim, csrf) identik dengan sebelum putaran ini.
- Tidak ada uji perilaku gateway yang berubah.

## Penutup wajib

- Tambahkan addendum Putaran 15 ke docs/LAPORAN-FASE-0.md (berkas lokal, memang tidak terlacak git).
- Laporkan commit hash, daftar berkas berubah, dan hasil gerbang akhir (gofmt, go vet, go test -race -count=1 ./... dengan hitungan top-level dan subtest dari output JSON mentah). Jangan deploy; Denia yang memverifikasi dan merilis sebagai 1.1.5.
