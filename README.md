# CPA Quota Manager

[English](README.en.md)

Penjaga kuota Claude untuk [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) (CPA) di Windows. Akun Claude yang mencapai batas pemakaian 5 jam atau 7 hari (misalnya 60 % dan 80 %) otomatis dikeluarkan dari rotasi, lalu dipakai lagi setelah kuotanya **terbukti** reset.

- **Plugin CPA** (disarankan): berjalan di dalam CLIProxyAPI, jadi tidak ada program kedua yang harus dinyalakan. Akun hanya dilewati, tidak dinonaktifkan.
- **Program mandiri**: satu `.exe` di samping CLIProxyAPI, untuk versi CPA yang belum mendukung plugin.
- [Ratakan kuota](#ratakan-kuota) (opsional): akun dengan pemakaian 7 hari terendah dipakai lebih dulu, supaya tidak ada akun yang menganggur.
- [Token dan biaya](#token-dan-biaya): total token yang terpakai dan nilainya dalam dolar, per model dan per akun (khusus plugin).
- Dashboard web lokal dan CLI untuk mengatur batas, melihat pemakaian, dan riwayat.
- Token OAuth tidak pernah dibaca, disalin, atau dicatat. Management key disimpan terenkripsi dengan DPAPI.

> [!NOTE]
> Proyek komunitas yang tidak berafiliasi dengan CLIProxyAPI maupun Anthropic.

## Pasang sebagai plugin

Kebutuhan: Windows 10/11 x64 dan CLIProxyAPI v8 yang *management secret key*-nya sudah diatur. Diuji dengan CLIProxyAPI v8.1.36.

1. Unduh `cpa-quota-manager-…-windows-amd64.zip` dari [Releases](https://github.com/bendra9901/cpa-quota-manager/releases/latest), lalu ekstrak.
2. Pastikan CLIProxyAPI sedang berjalan.
3. Klik dua kali **`Install.cmd`**.

Skrip menemukan CLIProxyAPI, meminta management key (password panel CPA), menyalin plugin, lalu bertanya sebelum menambahkan bagian `plugins` ke `config.yaml`. Cadangan `config.yaml` dibuat lebih dulu. CLIProxyAPI yang sedang berjalan langsung memuat plugin tanpa restart.

Periksa hasilnya dan atur batas di dashboard:

```powershell
cd "$env:LOCALAPPDATA\Programs\CPAQuotaManager"
.\cpa-quota-manager status
.\cpa-quota-manager dashboard
```

> [!TIP]
> Ingin melihat dulu tanpa ada akun yang dikeluarkan? Jalankan `.\cpa-quota-manager config set quota.monitor_only true`.

<details>
<summary>Pasang plugin secara manual</summary>

1. Jalankan `scripts\install.ps1`, lalu `cpa-quota-manager config set-key`.
2. Salin `dist\cpa-quota-manager.dll` ke folder `plugins` di sebelah `cli-proxy-api.exe`. Nama file jangan diubah.
3. Tambahkan ke `config.yaml` milik CLIProxyAPI:

```yaml
plugins:
  enabled: true
  dir: 'C:\path\ke\CLIProxyAPI\plugins'
  configs:
    cpa-quota-manager:
      enabled: true
      priority: 1
      # opsional; bawaannya %LOCALAPPDATA%\CPAQuotaManager\config.json
      # config_file: 'D:\cpa\quota\config.json'
```

</details>

**Memperbarui:** jalankan `Install.cmd` versi baru, lalu restart CLIProxyAPI. Bila nanti ingin kembali ke versi 1.2.0 atau lebih lama, cadangkan dulu `data\quota.db`: versi lama menolak database yang sudah diperbarui. **Mematikan:** ubah `enabled` milik `cpa-quota-manager` menjadi `false`; semua akun langsung kembali ke rotasi. **Mencopot:** hapus bagian itu dari `config.yaml`, hapus DLL-nya, lalu jalankan `scripts\uninstall.ps1`.

> [!IMPORTANT]
> Bila [ratakan kuota](#ratakan-kuota) menyala, matikan dulu fitur itu dan tunggu sampai `status` menampilkan `Balancing  off`, baru matikan atau copot plugin. Tanpa itu, CLIProxyAPI terus memakai urutan terakhir tanpa ada batas yang ditegakkan.

## Plugin atau program mandiri?

| | Plugin | Program mandiri |
|---|---|---|
| Yang harus menyala | CLIProxyAPI saja | CLIProxyAPI dan Quota Manager |
| Akun di atas batas | dilewati saat CPA memilih akun | benar-benar dinonaktifkan di CPA |
| Bila Quota Manager mati | hanya mati bersama CPA | batas tidak ditegakkan, akun nonaktif tetap nonaktif |
| [Token dan biaya](#token-dan-biaya) | dihitung | tidak tersedia |
| Perubahan pada CPA | bagian `plugins` di `config.yaml` | tidak ada |

Keduanya memakai pengaturan, riwayat, CLI, dan dashboard yang sama, dan tidak bisa aktif bersamaan. Saat berpindah, cooldown yang sedang berjalan ikut diteruskan.

Plugin berjalan di dalam proses CLIProxyAPI, seperti semua plugin CPA. Pasang hanya dari sumber yang Anda percaya, atau [build sendiri](#pengembangan).

## Program mandiri

> [!WARNING]
> Program mandiri benar-benar menonaktifkan akun di CLIProxyAPI. Mulailah dengan `--monitor-only`: pemakaian dicatat, tetapi tidak ada akun yang diubah.

```powershell
# Dari folder hasil ekstrak
powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1 -AddToPath

# Buka terminal baru
cpa-quota-manager config set-key
cpa-quota-manager start --background --monitor-only
cpa-quota-manager status

# Sudah yakin? Jalankan dengan penegakan batas
cpa-quota-manager stop
cpa-quota-manager start --background
```

Management key adalah nilai asli yang Anda pakai untuk masuk ke panel CLIProxyAPI, bukan hash di `config.yaml`.

## Perintah PowerShell

| Keperluan | Perintah |
|---|---|
| Pasang plugin | `.\scripts\install-plugin.ps1 [-CLIProxyExe …] [-CLIProxyConfig …] [-Yes]` |
| Build | `.\scripts\build-windows.ps1 [-Version 1.3.0] [-Arm64] [-Package] [-SkipTests]` |
| Pasang / perbarui | `.\scripts\install.ps1 [-AddToPath] [-Autostart]` |
| Copot | `.\scripts\uninstall.ps1 [-RemoveData] [-Force]` |
| Mulai | `.\scripts\start.ps1 [-MonitorOnly] [-Dashboard]` atau `cpa-quota-manager start --background` |
| Berhenti | `.\scripts\stop.ps1` atau `cpa-quota-manager stop` |
| Status | `cpa-quota-manager status` |
| Task Scheduler aktif | `cpa-quota-manager autostart enable` |
| Task Scheduler mati | `cpa-quota-manager autostart disable` |

Bila Windows menolak menjalankan skrip, awali dengan `powershell -ExecutionPolicy Bypass -File`.

`uninstall.ps1` menolak berjalan selama masih ada akun dalam cooldown, karena akun itu akan tetap nonaktif di CLIProxyAPI tanpa ada yang mengaktifkannya lagi.

## CLI

```text
start [--background] [--monitor-only] [--dashboard]
stop
status
accounts                          daftar akun
accounts show    <akun>           rincian dan batas yang berlaku
accounts enable  <akun>           aktifkan
accounts disable <akun>           nonaktifkan sampai Anda mengaktifkannya lagi
accounts adopt   <akun>           serahkan akun nonaktif ke Quota Manager
accounts set     <akun> [--monitor on|off|inherit] [--five N|inherit] [--seven N|inherit]
                        [--mode or|and|inherit] [--release all_clear|policy|inherit]
accounts reset   <akun>           kembali ke pengaturan global
quota [--refresh]
config | config path | config validate | config set <nama> <nilai> | config set-key
logs [-n N] [--events | --transitions]
dashboard [stop]
autostart [enable|disable]
version
```

`<akun>` boleh berupa ID, nama file, email, atau potongan unik darinya. Semua perintah menerima `--json` dan `--config <file>`. Kode keluar: `0` berhasil, `1` gagal, `2` salah penulisan perintah.

## Cara kerja

Setiap 3 menit program membaca daftar akun, meminta pemakaian tiap akun lewat CLIProxyAPI, lalu membandingkannya dengan batas.

```mermaid
stateDiagram-v2
    [*] --> Unknown
    Unknown --> Active: pemakaian terbaca, di bawah batas
    Active --> Cooldown: batas tercapai, dinonaktifkan Quota Manager
    Cooldown --> Active: window reset, jeda lewat, pemakaian terbukti di bawah batas
    Active --> ManuallyDisabled: Anda menonaktifkannya di sini
    Active --> ExternallyDisabled: dinonaktifkan di tempat lain
    ManuallyDisabled --> Active: Anda mengaktifkannya
    ExternallyDisabled --> Active: diaktifkan lagi
    ExternallyDisabled --> Cooldown: accounts adopt
    Active --> Error: pembacaan gagal
    Error --> Active: pembacaan berhasil
```

`Cooldown` terdiri dari `Cooldown5Hour`, `Cooldown7Day`, dan `CooldownBoth`.

Aturan yang selalu berlaku:

- **Waktu reset saja tidak cukup.** Setelah reset ditambah jeda 2 menit, pemakaian dibaca ulang. Akun baru aktif bila angkanya memang di bawah batas.
- **Hanya akun yang dinonaktifkan Quota Manager yang diaktifkan otomatis.** Akun yang Anda atau alat lain nonaktifkan tidak disentuh.
- **Galat bukan nol.** Bila kuota gagal dibaca, akun tidak dianggap kosong ataupun penuh; statusnya dibiarkan dan dicoba lagi.
- **Angka terakhir tetap ditegakkan.** Pemakaian tidak bisa turun sebelum window reset. Jadi bila kuota sedang tidak terbaca (misalnya 429) sedangkan angka terakhir sudah melewati batas, akun tetap dinonaktifkan.
- **Mengaktifkan akun saat cooldown dihormati.** Penegakan untuk akun itu berhenti sementara sampai window yang terlampaui reset.
- **Setiap perubahan dicatat sebelum dikirim, lalu diperiksa sesudahnya,** sehingga crash di tengah jalan bisa dipulihkan.

## Ratakan kuota

CLIProxyAPI membagi *jumlah request* dengan rata, tetapi pemakaian kuotanya bisa tetap timpang. Nyalakan fitur ini agar akun yang kuota 7 harinya paling sedikit terpakai selalu dipakai lebih dulu:

```powershell
cpa-quota-manager config set balance.enabled true
cpa-quota-manager config set balance.min_gap 2   # opsional
```

Pengaturan yang sama ada di dashboard, halaman **Quota settings**.

- **Kapan akun berganti?** Saat akun yang dipakai sudah `balance.min_gap` poin atau lebih di atas akun terendah, atau saat ia mencapai batas atau tidak bisa dipakai. Ini dinilai pada setiap pemeriksaan kuota. Contoh dengan nilai 2: 13 % lawan 12 % tetap, 14 % lawan 12 % pindah.
- **Caranya:** Quota Manager mengatur `priority` akun Claude di CLIProxyAPI. Bila akun pertama gagal, CLIProxyAPI memakai akun berikutnya. Priority yang Anda ubah sendiri akan ditimpa selama fitur ini menyala.
- **Melihatnya:** `cpa-quota-manager status` dan tanda *Used first* di dashboard. Setiap pergantian tercatat di `logs --events`.
- **Mematikan:** `config set balance.enabled false` mengembalikan priority semula pada pemeriksaan berikutnya. `status` menampilkan `Balancing  off` setelah semuanya kembali. Lakukan ini **sebelum** mematikan atau mencopot Quota Manager, dan pastikan `monitor_only` mati.
- **Kuota tidak terbaca:** angka terakhir tetap dipakai. Setelah sekitar 15 menit tanpa pembacaan, akun itu ditempatkan di belakang akun yang angkanya masih baru.

Hasilnya bertahap, karena jadwal reset tiap akun berbeda. Hampir semua request masuk ke satu akun pada satu waktu, jadi kuota 5 jam akun itu naik lebih cepat; batas 5 jam tetap menjaganya. Bila `session-affinity` CLIProxyAPI menyala, sesi yang sudah terikat tetap di akun lamanya.

## Token dan biaya

Plugin menjumlahkan token setiap permintaan Claude yang lewat CLIProxyAPI, lalu menghitung nilainya dengan harga API resmi Anthropic.

- **Dashboard, halaman Overview:** total sejak awal, hari ini, 7 hari, dan 30 hari terakhir.
- **Dashboard, halaman Usage analytics:** rincian per model dan per akun untuk periode yang Anda pilih.
- **CLI:** baris `Tokens` di `cpa-quota-manager status`, atau bagian `usage` di `status --json`.

> [!NOTE]
> Angka dolar adalah **nilai setara harga API**, bukan tagihan Anda. Langganan Claude dibayar tetap, berapa pun tokennya.

- **Mulai dari nol.** Permintaan sebelum fitur ini terpasang, dan yang tidak lewat CLIProxyAPI, tidak tercatat.
- **Hanya Claude,** termasuk API key Claude di CLIProxyAPI. Provider lain tidak dihitung.
- **Yang diperhitungkan:** input, tulis cache (5 menit dan 1 jam), baca cache, output, *fast mode*, dan harga prompt panjang Haiku 5.5. **Yang tidak:** biaya di luar token, seperti pencarian web, dan tambahan harga untuk pemrosesan khusus wilayah AS. CLIProxyAPI tidak melaporkan keduanya ke plugin.
- **Harga** berasal dari [daftar harga Anthropic](https://platform.claude.com/docs/en/about-claude/pricing) per 28 Desember 2026 dan ikut di dalam program. Token dari model yang harganya belum dikenal tetap dijumlahkan dan disebut terpisah; nilainya muncul, juga untuk masa lalu, setelah Anda memasang versi yang mengenalnya.
- **Program mandiri** tidak bisa menghitungnya, karena CLIProxyAPI hanya melaporkan token ke plugin.

## Konfigurasi

Lokasi file, sesuai urutan pencarian:

1. `--config <file>`
2. variabel lingkungan `CPAQM_CONFIG`
3. `config.json` di sebelah `.exe` (mode portabel)
4. `%LOCALAPPDATA%\CPAQuotaManager\config.json`

File dibuat otomatis dengan nilai bawaan. Contohnya ada di [`configs/config.example.json`](configs/config.example.json). Perubahan pada file dibaca ulang tanpa restart; bila isinya tidak valid, konfigurasi terakhir yang valid tetap dipakai.

| Nama | Bawaan | Arti |
|---|---|---|
| `cliproxy.base_url` | `http://127.0.0.1:8317` | Alamat CLIProxyAPI. Host non-lokal wajib `https` |
| `cliproxy.management_key` | kosong | Isi lewat `config set-key`. Teks polos di file langsung dienkripsi saat dibaca |
| `quota.five_hour.threshold` | `60` | Batas window 5 jam (%) |
| `quota.seven_day.threshold` | `80` | Batas window 7 hari (%) |
| `quota.*.enabled` | `true` | Tegakkan batas window ini |
| `quota.enforcement_mode` | `or` | `or`: salah satu batas cukup. `and`: semua batas harus tercapai |
| `quota.cooldown_release` | `all_clear` | `all_clear`: semua window harus di bawah batas. `policy`: cukup saat aturan `and` tidak lagi terpenuhi |
| `quota.monitor_only` | `false` | Hanya mencatat, tidak pernah mengubah akun |
| `quota.poll_interval_minutes` | `3` | Jarak antar pemeriksaan |
| `quota.reset_buffer_minutes` | `2` | Jeda setelah reset |
| `quota.retry_count` | `2` | Percobaan ulang per pembacaan |
| `quota.max_concurrent_requests` | `2` | Akun yang diperiksa bersamaan |
| `balance.enabled` | `false` | [Ratakan kuota](#ratakan-kuota): akun dengan pemakaian 7 hari terendah dipakai dulu |
| `balance.min_gap` | `2` | Selisih pemakaian 7 hari (poin, 1–50) sebelum pindah akun |
| `process.mode` | `standalone` | `managed`: jalankan CLIProxyAPI bila belum berjalan |
| `process.executable_path` | kosong | Wajib untuk mode `managed`. Path lengkap di drive lokal |
| `process.stop_managed_process_on_exit` | `false` | Hentikan CLIProxyAPI yang dijalankan program ini saat berhenti |
| `dashboard.enabled` | `false` | Jalankan dashboard bersama mesin |
| `dashboard.port` | `8318` | Port dashboard, hanya di loopback |
| `storage.retention_days` | `90` | Lama riwayat disimpan. Jumlah token disimpan seterusnya |

```powershell
cpa-quota-manager config set quota.five_hour.threshold 55
cpa-quota-manager accounts set budi@example.com --five 40 --mode and
```

### Mode proses

- **`standalone`** (bawaan): CLIProxyAPI Anda jalankan sendiri; Quota Manager hanya terhubung.
- **`managed`**: Quota Manager menjalankan CLIProxyAPI bila belum berjalan dan menghidupkannya lagi setelah crash. Instance yang sudah berjalan dipakai apa adanya. Yang dihentikan hanya proses yang ia jalankan sendiri.

```powershell
cpa-quota-manager config set process.executable_path "$env:LOCALAPPDATA\Programs\CLIProxyAPI\cli-proxy-api.exe"
cpa-quota-manager config set process.mode managed
```

## Dashboard

```powershell
cpa-quota-manager dashboard
```

Perintah ini menyalakan dashboard dan mencetak tautan akses seperti `http://cpaqm-….localhost:8318/login?key=…`.

- Tautan hanya bisa dipakai **sekali**, dalam 10 menit. Untuk browser lain, jalankan perintahnya lagi.
- Sesi berakhir setelah 12 jam atau saat dashboard berhenti. Nama host acak membuat cookie sesi tidak terkirim ke layanan lain di `127.0.0.1`.
- Program yang dijalankan pada mode `managed` hanya dapat diubah lewat CLI atau file konfigurasi, tidak dari browser.

Mesin pemantau (plugin atau program mandiri) harus sedang berjalan.

## Autostart

Hanya untuk program mandiri; plugin menyala bersama CLIProxyAPI. `cpa-quota-manager autostart enable` membuat task **CPA Quota Manager** di Task Scheduler: berjalan saat Anda login, tanpa hak administrator, tanpa batas waktu. Bila kebijakan komputer melarangnya, program memakai kunci registry `Run` milik user. Jendela konsol bisa berkedip sesaat ketika login.

Jalankan dari `.exe` yang sudah terpasang, sebab task menyimpan lokasi file tersebut.

## Data dan privasi

Di folder konfigurasi:

- `data\quota.db`: status akun, riwayat pemakaian, jumlah token per jam, akun, dan model, serta log audit (SQLite). Isi percakapan tidak pernah disimpan.
- log berputar, maksimal 3 file @ 5 MB, dengan rahasia disamarkan.

Alamat email akun ikut tersimpan di database agar daftar akun mudah dibaca. Program hanya menghubungi CLIProxyAPI; permintaan kuota ke Anthropic diteruskan oleh CLIProxyAPI. Tidak ada telemetri.

## Batasan

- Bila semua akun melewati batas, CLIProxyAPI menjawab dengan galat *no auth available* sampai salah satunya reset.
- Permintaan yang sedang berjalan pada akun yang baru dinonaktifkan tetap selesai di akun itu. Sesi **tidak** dipindahkan.
- Bila *session affinity* CLIProxyAPI diatur agar jarang berpindah, sesi yang terikat ke akun nonaktif dapat menerima galat sampai ikatannya dilepas.
- Endpoint pemakaian Claude tidak didokumentasikan secara publik dan dapat berubah. Bila formatnya berubah, status menjadi *Unknown* atau *Error* dan akun tidak diubah.
- Pemakaian diperiksa berkala, jadi batas bisa terlewati sedikit di antara dua pemeriksaan.

## Pengembangan

Butuh Go 1.27 atau lebih baru. Plugin berupa DLL, jadi juga butuh compiler C: gcc atau clang di `PATH`, atau [llvm-mingw](https://github.com/mstorsjo/llvm-mingw/releases) di `%LOCALAPPDATA%\Programs\llvm-mingw`.

```powershell
.\scripts\build-windows.ps1  # gofmt, vet, tes, lalu build ke dist\
go test ./...
go run ./tests/mockcpa      # CLIProxyAPI tiruan di 127.0.0.1:18317, key: mock-management
```

Tes hanya memakai akun dan respons tiruan.

| Folder | Isi |
|---|---|
| `internal/rotation` | State machine akun |
| `internal/plugin`, `cmd/cpa-quota-manager-plugin` | Plugin CLIProxyAPI |
| `internal/backend` | Melewati akun (plugin) atau menonaktifkannya (mandiri) |
| `internal/quota` | Pembacaan dan evaluasi kuota |
| `internal/usage` | Jumlah token dan daftar harga (`price.go`) |
| `internal/cliproxy` | Satu-satunya tempat yang mengenal Management API |
| `internal/process` | Mode `managed` |
| `internal/scheduler`, `internal/storage` | Jadwal pemeriksaan, SQLite |
| `internal/cli`, `internal/web`, `web` | CLI dan dashboard |

Dokumen lain: [pemecahan masalah](docs/TROUBLESHOOTING.md) dan [integrasi dengan CLIProxyAPI](docs/INTEGRATION.md).

## Lisensi

[MIT](LICENSE). Komponen pihak ketiga: [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
