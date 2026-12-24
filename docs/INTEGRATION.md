# Integrasi dengan CLIProxyAPI

Fakta di halaman ini berasal dari kode sumber CLIProxyAPI v8.1.36, `docs/management-api-v8.md` di repo tersebut, dan panel bawaannya. Semua pengetahuan tentang API ini berada di `internal/cliproxy`.

## Endpoint yang dipakai

| Keperluan | v8 | v0 (versi lama) |
|---|---|---|
| Daftar akun | `GET /v8/management/credentials` | `GET /v0/management/auth-files` |
| Aktif / nonaktif | `PATCH /v8/management/credentials/status` | `PATCH /v0/management/auth-files/status` |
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

## Pengaruh pada rotasi

- Akun nonaktif tidak dipilih untuk permintaan baru.
- Permintaan yang sedang berjalan tidak terpengaruh. Tidak ada pemindahan sesi.
- Dengan *session affinity* yang hanya berpindah karena kuota atau tidak pernah berpindah, sesi terikat dapat menerima galat. Pada v8 ikatan dapat dilepas lewat `DELETE /v8/management/routing/session-affinity`; Quota Manager tidak melakukannya.

## Cakupan verifikasi

| Bagian | Cara verifikasi |
|---|---|
| Bentuk permintaan dan respons Management API | Kode sumber v8.1.36, server tiruan |
| Siklus cooldown, pemulihan crash, koneksi putus | Tes otomatis dengan server tiruan |
| Mode `managed`, autostart, dashboard | Dijalankan di Windows 11 dengan server tiruan |

Tes tidak pernah menonaktifkan akun Claude sungguhan. Pemeriksaan pertama pada instalasi nyata sebaiknya memakai `quota --refresh` dan `start --monitor-only`.
