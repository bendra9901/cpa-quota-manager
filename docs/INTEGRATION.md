# Integrasi dengan CLIProxyAPI

Fakta di halaman ini berasal dari kode sumber CLIProxyAPI v8.1.36, `docs/management-api-v8.md` di repo tersebut, dan panel bawaannya. Semua pengetahuan tentang API ini berada di `internal/cliproxy`.

## Endpoint yang dipakai

| Keperluan | v8 | v0 (versi lama) |
|---|---|---|
| Daftar akun | `GET /v8/management/credentials` | `GET /v0/management/auth-files` |
| Aktif / nonaktif | `PATCH /v8/management/credentials/status` | `PATCH /v0/management/auth-files/status` |
| Urutan pemakaian (`priority`) | `PATCH /v8/management/credentials/fields` | `PATCH /v0/management/auth-files/fields` |
| Permintaan ke provider | `POST /v8/management/requests/api-call` | `POST /v0/management/api-call` |

- Autentikasi: `Authorization: Bearer <management key>`. Lima kegagalan memblokir alamat selama 30 menit.
- Versi API dideteksi otomatis. Versi CLIProxyAPI dibaca dari header `X-CPA-VERSION`.

## Membaca kuota

Quota Manager meminta CLIProxyAPI menjalankan:

```text
GET https://api.anthropic.com/api/oauth/usage
Authorization: Bearer $TOKEN$
anthropic-beta: oauth-2025-04-20
```

`$TOKEN$` diganti oleh CLIProxyAPI di dalam prosesnya, sehingga token tidak pernah sampai ke Quota Manager. Dari respons hanya `five_hour` dan `seven_day` yang dibaca: `utilization` (persen terpakai) dan `resets_at`. Panel CLIProxyAPI memakai endpoint yang sama. Field yang hilang atau tidak wajar dianggap *tidak diketahui*, bukan nol.

Akun nonaktif tetap diperbarui tokennya oleh CLIProxyAPI, jadi kuota selama cooldown tetap dapat diperiksa.

## Siapa yang menonaktifkan akun?

CLIProxyAPI tidak mencatat pelakunya. Urutan yang dipakai:

1. Simpan niat perubahan ke SQLite.
2. Baca status terbaru. Bila sudah diubah pihak lain, anggap sebagai perubahan mereka.
3. Kirim `PATCH`, lalu baca ulang untuk memastikan.
4. Bila program mati di antaranya, `updated_at` dicocokkan dengan waktu niat (−2 s sampai +60 s). Tanpa bukti yang cocok, akun menjadi `ExternallyDisabled`.

Yang tidak dapat dideteksi: pihak lain "menonaktifkan" akun yang sudah nonaktif karena cooldown. Tidak ada yang berubah di CLIProxyAPI, jadi akun itu tetap akan diaktifkan setelah reset. Gunakan `accounts disable` agar tetap nonaktif.

## Plugin

Plugin memakai ABI 1 CLIProxyAPI (DLL native, pesan JSON) dan dua kemampuan: `scheduler` untuk melewati akun dan `usage_plugin` untuk menghitung token.

- Untuk setiap permintaan CLIProxyAPI memanggil `scheduler.pick`. Plugin menjawab `handled: false` dan `exclude_candidates` berisi akun yang harus dilewati. CLIProxyAPI tetap memilih sendiri di antara akun yang tersisa, dengan strategi yang Anda atur.
- Jawaban itu sudah disiapkan di memori, jadi permintaan tidak pernah menunggu pembacaan kuota atau database.
- Daftar akun yang dilewati disimpan di `quota.db` sebelum berlaku, dan dimuat lagi sebelum CLIProxyAPI melayani permintaan pertama.
- Kuota tetap dibaca lewat Management API di atas. Plugin sengaja tidak memakai `host.auth.get`, karena fungsi itu menyerahkan token OAuth.
- Akun yang terlanjur dinonaktifkan program mandiri diaktifkan lewat Management API setelah kuotanya terbukti reset.
- Setelah setiap permintaan CLIProxyAPI mengirim `usage.handle` di latar belakang. Plugin hanya mengambil waktu, ID akun, model, tier, dan jumlah token, lalu menambahkannya ke satu baris per jam, akun, model, dan tier di tabel `usage`. Biaya tidak disimpan, tetapi dihitung saat ditampilkan.
- Bila penulisan ke `quota.db` gagal, jumlahnya ditahan di memori dan dicoba lagi. Saat CLIProxyAPI dimatikan paksa, permintaan yang baru saja selesai bisa tidak tercatat.
- Dibutuhkan *plugin schema* 10 atau lebih baru; CLIProxyAPI yang lebih lama ditolak dengan pesan yang jelas.

## Ratakan kuota

Dipakai hanya bila `balance.enabled` menyala, dengan cara yang sama untuk plugin dan program mandiri.

- Isi permintaan hanya `name` dan `priority`. CLIProxyAPI menyimpan setiap field lain ke file akun, jadi tidak ada yang ditambahkan.
- Akun Claude mendapat nilai berurutan tepat di atas priority asli tertinggi di antara mereka, sehingga API key cadangan tidak naik ke depan. CLIProxyAPI memakai angka tertinggi yang tersedia. Hanya nilai yang berubah yang dikirim.
- Priority asli disimpan di `quota.db` sebelum penulisan pertama dan dikembalikan saat fitur dimatikan. Akun tanpa priority kembali ke `0`, yang bagi CLIProxyAPI sama artinya.

## Pengaruh pada rotasi

- Akun nonaktif tidak dipilih untuk permintaan baru.
- Permintaan yang sedang berjalan tidak terpengaruh. Tidak ada pemindahan sesi.
- Dengan *session affinity* yang hanya berpindah karena kuota atau tidak pernah berpindah, sesi terikat dapat menerima galat. Pada v8 ikatan dapat dilepas lewat `DELETE /v8/management/routing/session-affinity`; Quota Manager tidak melakukannya.

## Cakupan verifikasi

| Bagian | Cara verifikasi |
|---|---|
| Bentuk permintaan dan respons Management API | Kode sumber v8.1.36, server tiruan |
| Siklus cooldown, pemulihan crash, koneksi putus | Tes otomatis dengan server tiruan |
| Plugin: dimuat dan dimatikan saat CPA berjalan, akun dilewati, bertahan setelah CPA dimatikan paksa | CLIProxyAPI v8.1.36 asli yang terpisah, akun palsu, akses internet diblokir |
| Token dan biaya: jawaban biasa dan streaming, permintaan paralel, plugin dimulai ulang di tengah lalu lintas, CPA dimatikan paksa | CLIProxyAPI v8.1.36 asli yang terpisah, server Anthropic tiruan, API key palsu |
| Mode `managed`, autostart, dashboard | Dijalankan di Windows 11 dengan server tiruan |

Tes tidak pernah menonaktifkan akun Claude sungguhan. Pemeriksaan pertama pada instalasi nyata sebaiknya memakai `quota --refresh` dan `start --monitor-only`.
