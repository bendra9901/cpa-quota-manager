# Desain: ratakan kuota (`balance`)

Status: disetujui · 2026-12-24

## Tujuan

Pemakaian kuota semua akun Claude dibuat berdekatan, supaya tidak ada akun yang menganggur sementara akun lain hampir habis.

Keadaan sekarang: CLIProxyAPI (CPA) membagi *jumlah request* dengan rata, tetapi pemakaian 7 hari tetap 40 % di satu akun dan 11–18 % di empat akun lain. Batas 60 % jarang tercapai, jadi batas itu tidak ikut meratakan.

**Tidak termasuk:** rolling berdasarkan waktu, perataan kuota 5 jam, akun selain Claude OAuth, dan mengatur pemakaian yang terjadi di luar CPA (hanya ikut dihitung).

**Dianggap gagal bila:** semua akun tidak bisa dipakai karena fitur ini, batas 60 %/80 % terlewati karenanya, akun berganti bolak-balik, atau priority asli pengguna hilang.

## Pendekatan

| Pilihan | Kelebihan | Kekurangan |
|---|---|---|
| **A. Atur `priority` di CPA, akun terendah dulu (dipilih)** | CPA otomatis turun ke akun berikutnya bila akun utama gagal. Berlaku untuk plugin dan program mandiri | Priority tersimpan di file akun, jadi harus dikembalikan saat dimatikan |
| B. Plugin memilih akun untuk tiap request | Tidak menulis apa pun ke CPA | Hanya untuk plugin, dan melewati `session-affinity` CPA |
| C. Rolling tiap N menit | Mudah ditebak | Meratakan waktu, bukan pemakaian. Akun 40 % tetap mendapat giliran |

## Perilaku

Langkah ini berjalan di akhir tiap pemeriksaan kuota, setelah batas ditegakkan.

1. **Akun yang layak:** terdaftar di CPA, tidak sedang cooldown atau nonaktif, dan tidak perlu login ulang.
2. **Akun utama** diingat di `quota.db`. Saat fitur baru dinyalakan belum ada akun utama, jadi akun terendah langsung dipilih.
3. **Akun utama diganti** bila:
   - pemakaian 7 harinya ≥ akun layak terendah + `min_gap`, atau
   - ia tidak lagi layak.
4. **Penggantinya** adalah akun layak dengan pemakaian 7 hari terendah. Bila sama, yang pemakaian 5 jamnya lebih rendah, lalu urutan ID.
5. **Urutan priority:** akun utama paling tinggi, lalu akun layak lain dari pemakaian terendah, lalu akun yang tidak layak. Nilainya berurutan tepat di atas priority asli tertinggi, supaya API key cadangan tidak naik ke depan. Hanya nilai yang berubah yang dikirim.

Contoh dengan `min_gap` 2: utama 13 % dan terendah 12 % → tetap. Utama 14 % dan terendah 12 % → pindah.

### Keadaan khusus

| Keadaan | Yang terjadi |
|---|---|
| Kuota gagal dibaca | Angka terakhir akun itu yang dipakai. Bila lebih tua dari 15 menit (atau 3 kali jarak pemeriksaan), akun ditempatkan setelah akun yang angkanya baru |
| Akun belum pernah terbaca, atau pemantauannya dimatikan | Tetap bisa dipakai, tetapi ditempatkan setelah akun yang angkanya diketahui |
| Tidak ada akun layak | Priority tidak diubah |
| Priority gagal ditulis | Dicatat, dicoba lagi pada pemeriksaan berikutnya. Penegakan batas tidak terganggu |
| Priority diubah lewat panel CPA saat fitur menyala | Ditimpa pada pemeriksaan berikutnya |
| `monitor_only` menyala | Tidak ada priority yang ditulis, termasuk pengembalian |

### Menyalakan dan mematikan

- Priority asli disimpan di `quota.db` **sebelum** penulisan pertama ke tiap akun, sehingga tidak hilang bila program mati di tengah jalan.
- Saat dimatikan, priority asli dikembalikan pada pemeriksaan berikutnya. Yang gagal dicoba lagi sampai berhasil. Akun yang tadinya tanpa priority menjadi `0`, yang artinya sama bagi CPA.
- Bila Quota Manager berhenti saat fitur menyala, urutan terakhir tetap berlaku. Sebelum mencopot, fitur ini harus dimatikan dulu; hal ini ditulis di README.

## Pengaturan

| Nama | Bawaan | Arti |
|---|---|---|
| `balance.enabled` | `false` | Nyala/mati |
| `balance.min_gap` | `2` | Selisih poin kuota 7 hari sebelum pindah akun, bilangan bulat 1–50 |

Keduanya bisa diubah lewat dashboard (halaman Quota) dan `config set`, tanpa restart. File konfigurasi lama tetap berlaku.

Akun utama terlihat di `status` dan dashboard. Tiap pergantian dicatat di log peristiwa beserta alasannya, misalnya `akun-b 14% → akun-c 12%`.

## Bagian yang berubah

- `internal/config`: bagian `balance` dan validasinya.
- `internal/cliproxy`: membaca `priority`, dan menulisnya lewat `PATCH …/credentials/fields` (v8) atau `…/auth-files/fields` (v0).
- `internal/rotation`: `balance.go` baru. Penentuan urutan berupa fungsi murni, terpisah dari penulisannya.
- `internal/app`, `internal/cli`, `internal/web`: pengaturan dan tampilan.
- `tests/mock`: dukungan `priority`.
- `README.md`, `README.en.md`, `docs/INTEGRATION.md`, `configs/config.example.json`.

## Pengujian

- **Urutan:** tepat di bawah dan tepat pada `min_gap`, nilai sama, akun utama cooldown, kuota baru reset, angka tidak diketahui, tidak ada akun layak.
- **Alur dengan server tiruan:** menyalakan, pindah akun, mematikan dan priority kembali, mati di tengah penulisan, penulisan gagal, `monitor_only`, plugin dan program mandiri, API v8 dan v0.
- Tes tidak menyentuh akun Claude sungguhan.

## Batasan

- Hasilnya bertahap, dan angka tidak akan persis sama karena jadwal reset tiap akun berbeda.
- Hampir semua request masuk ke satu akun pada satu waktu, jadi kuota 5 jam akun itu naik lebih cepat. Batas 60 % tetap menjaganya.
- Bila `session-affinity` CPA menyala, sesi yang sudah terikat tetap di akun lamanya.
