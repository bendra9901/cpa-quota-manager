# Pemecahan masalah

Mulai dari tiga perintah ini:

```powershell
cpa-quota-manager status
cpa-quota-manager logs -n 50
cpa-quota-manager logs --events
```

## Plugin

**`status` menampilkan `not running` padahal plugin sudah dipasang**
Cari `cpa-quota-manager` di log CLIProxyAPI. Penyebab umum: `plugins.enabled` atau `enabled` milik plugin belum `true`, `dir` salah (path relatif dihitung dari folder kerja CPA), nama DLL diubah, atau CLIProxyAPI terlalu lama.

**`the standalone Quota Manager is running`**
Program mandiri masih aktif. Jalankan `cpa-quota-manager stop` dan `cpa-quota-manager autostart disable`; plugin mengambil alih dalam beberapa detik.

**Akun dilewati, tetapi panel CLIProxyAPI menampilkannya aktif**
Memang begitu: plugin tidak menonaktifkan akun. Lihat keadaannya dengan `cpa-quota-manager accounts` atau dashboard.

**Token dan biaya tetap kosong, atau lebih kecil dari perkiraan**
Yang dihitung hanya permintaan Claude yang lewat CLIProxyAPI sejak versi ini terpasang, dan hanya oleh plugin, bukan program mandiri. Setelah memperbarui, restart CLIProxyAPI, lalu pastikan `cpa-quota-manager status` menampilkan `plugin inside CLIProxyAPI`.

**`tokens of models without a known price`**
Model itu lebih baru daripada daftar harga di dalam program. Tokennya tetap dihitung; biayanya muncul setelah Anda memasang versi yang mengenal harganya.

**`auth_not_found: no auth available`**
Semua akun sedang dilewati. Naikkan batas, atau aktifkan salah satu: `cpa-quota-manager accounts enable <akun>`.

## Koneksi

**`no management key configured`**
Jalankan `cpa-quota-manager config set-key`.

**`CLIProxyAPI rejected the management key`**
Key salah. CLIProxyAPI memblokir alamat selama 30 menit setelah 5 kali gagal, jadi program ini tidak mencoba ulang key yang ditolak secara otomatis. Simpan key yang benar dengan `config set-key`. Bila masih ditolak, tunggu 30 menit atau restart CLIProxyAPI. Gunakan key asli, bukan hash dari `config.yaml`.

**`CLIProxyAPI does not expose a supported Management API`**
Secret key belum diatur di CLIProxyAPI, sehingga Management API mati, atau `cliproxy.base_url` menunjuk ke layanan lain.

**`No connection could be made`**
CLIProxyAPI tidak berjalan atau port berbeda. Periksa dengan `Test-NetConnection 127.0.0.1 -Port 8317`. Status akun tidak berubah selama koneksi putus; program mencoba lagi dengan jeda yang makin panjang.

**`management key cannot be decrypted by this Windows user`**
Enkripsi DPAPI terikat pada user Windows yang menyimpannya. File konfigurasi dari PC atau user lain memerlukan `config set-key` lagi.

## Akun

**Akun berstatus `Error` dengan 401**
Token akun ditolak Anthropic. Biasanya CLIProxyAPI memperbaruinya sendiri. Bila menetap, login ulang akun itu di CLIProxyAPI.

**`Anthropic rate limited the usage request (429)`**
Kuota akun itu terlalu sering dicek, bukan habis. Pengecekan dari panel CLIProxyAPI, Quota Manager, dan alat lain dihitung bersama. Quota Manager menjeda akun tersebut sesuai permintaan Anthropic, atau 5 menit dan makin lama bila berulang. Selama itu, angka terakhir tetap dipakai untuk menegakkan batas. Hindari menekan refresh berulang kali, dan naikkan `quota.poll_interval_minutes` bila sering terjadi.

**Akun tetap nonaktif setelah window reset**
Lihat alasannya: `cpa-quota-manager accounts show <akun>`.

- *waiting for the verification buffer*: tunggu jeda setelah reset.
- Window lain masih di atas batas: `all_clear` menunggu semuanya turun.
- `ManuallyDisabled` atau `ExternallyDisabled`: tidak pernah diaktifkan otomatis. Pakai `accounts enable`, atau `accounts adopt` agar Quota Manager mengurusnya.
- *must sign in again*: login ulang di CLIProxyAPI.
- `monitor_only` aktif: tidak ada akun yang diubah.

**`disabled, but it cannot be proven that Quota Manager did it`**
Program terhenti tepat ketika menonaktifkan akun dan tidak dapat memastikan siapa pelakunya. Demi aman, akun dianggap dinonaktifkan pihak lain. Jalankan `accounts adopt <akun>` bila memang milik Quota Manager.

**Akun aktif padahal di atas batas**
Akun itu diaktifkan manual, di sini atau di panel CLIProxyAPI. Penegakan berlanjut setelah window reset. Untuk mengeluarkannya sekarang: `accounts disable <akun>`.

**Ratakan kuota menyala, tetapi akun tidak berganti**
Lihat akun yang sedang dipakai dengan `cpa-quota-manager status`, lalu bandingkan kolom 7 hari di `cpa-quota-manager quota`.

- Selisihnya belum mencapai `balance.min_gap`: ini normal, pergantian terjadi begitu selisihnya cukup.
- `monitor_only` aktif: priority tidak pernah diubah, juga tidak dikembalikan.
- `session-affinity` CLIProxyAPI menyala: sesi lama tetap di akunnya, hanya sesi baru yang pindah.
- `set credential priority: HTTP …` pada baris *Last problem*: CLIProxyAPI menolak perubahan. Quota Manager mencoba lagi pada pemeriksaan berikutnya.

**Akun tidak muncul**
Hanya akun Claude OAuth yang dipantau. API key dan provider lain dilewati.

## Program

**`another Quota Manager instance is already using this data folder`**
Sudah ada instance yang berjalan. Pakai `status` dan `stop`.

**`the background process ended during startup`**
Buka log yang disebut dalam pesan, atau jalankan `cpa-quota-manager start` tanpa `--background` untuk melihat galatnya langsung. Cek konfigurasi dengan `config validate`.

**Program mati sendiri**
`logs --events` menampilkan `app.interrupted` bila proses sebelumnya tidak berhenti secara normal. Bila penyebabnya crash, jejaknya ada di `data\logs\crash.log`. Beberapa terminal mematikan semua proses miliknya saat tab ditutup. Program melepaskan diri bila terminal mengizinkannya; bila tidak, mulai lewat Task Scheduler (`autostart enable`, lalu `schtasks /run /tn "CPA Quota Manager"`).

**Dashboard menampilkan halaman akses ditolak**
Tautan akses hanya berlaku sekali, dan sesi berakhir setelah 12 jam atau saat dashboard berhenti. Jalankan `cpa-quota-manager dashboard` untuk tautan baru. Alamat `127.0.0.1:8318` langsung memang selalu ditolak.

**Tautan `….localhost` tidak terbuka**
Chrome, Edge, dan Firefox mengenali nama itu tanpa pengaturan. Bila browser Anda memakai proxy, kecualikan `*.localhost`.

**Port 8318 terpakai**
Dashboard memerlukan port itu di `127.0.0.1` dan `[::1]`, dan menolak menyala bila salah satunya dipakai program lain. Ganti portnya: `cpa-quota-manager config set dashboard.port 8320`, lalu jalankan `dashboard` lagi.

**Autostart tidak berjalan**
Periksa `cpa-quota-manager autostart`. Task menyimpan lokasi `.exe`, jadi jalankan `autostart enable` lagi setelah file dipindah. Uji langsung:

```powershell
schtasks /run /tn "CPA Quota Manager"
schtasks /query /tn "CPA Quota Manager" /v /fo list
```

**SmartScreen atau antivirus memperingatkan**
File `.exe` tidak ditandatangani secara digital. Build sendiri dari sumber bila ragu.

## Mengembalikan keadaan

Quota Manager tidak mengubah file CLIProxyAPI. Untuk berhenti memakainya:

```powershell
cpa-quota-manager accounts                  # cari akun yang masih cooldown
cpa-quota-manager accounts enable <akun>
cpa-quota-manager stop
cpa-quota-manager autostart disable
```

Akun juga dapat diaktifkan dari panel CLIProxyAPI.
