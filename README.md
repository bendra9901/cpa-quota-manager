# CPA Quota Manager

Pendamping ringan untuk [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) di Windows. Program ini memantau pemakaian kuota 5 jam dan 7 hari pada setiap akun Claude OAuth, mengeluarkan akun dari rotasi saat batasnya tercapai, lalu mengaktifkannya lagi setelah kuotanya **terbukti** reset.

- Satu file `.exe` (±15 MB). Tidak perlu Docker, Node.js, atau hak administrator.
- CLI adalah antarmuka utama. Dashboard web lokal bersifat opsional.
- CLIProxyAPI tidak diubah: semua dilakukan lewat Management API resminya.
- Token OAuth tidak pernah dibaca, disalin, atau dicatat. Management key disimpan terenkripsi dengan DPAPI.

> [!WARNING]
> Dalam mode biasa, program ini benar-benar menonaktifkan akun di CLIProxyAPI. Mulailah dengan `--monitor-only`: pemakaian dicatat, tetapi tidak ada akun yang diubah.

## Kebutuhan

- Windows 10/11 atau Windows Server, x64 atau ARM64.
- CLIProxyAPI dengan Management API aktif (secret key sudah diatur). Diverifikasi terhadap kode sumber v8.1.36; jalur `/v0/management` untuk versi lama juga didukung.
- Go 1.27 atau lebih baru, hanya untuk build dari sumber.

## Mulai cepat

```powershell
# 1. Build (gofmt, vet, dan semua tes ikut dijalankan)
powershell -ExecutionPolicy Bypass -File .\scripts\build-windows.ps1

# 2. Pasang untuk user ini
powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1 -AddToPath

# 3. Buka terminal baru, simpan management key CLIProxyAPI (input tidak ditampilkan)
cpa-quota-manager config set-key

# 4. Baca kuota sekali tanpa menjalankan mesin pemantau dan tanpa mengubah akun
cpa-quota-manager quota --refresh

# 5. Pantau dulu tanpa mengubah akun
cpa-quota-manager start --background --monitor-only
cpa-quota-manager status

# 6. Sudah yakin? Jalankan dengan penegakan batas
cpa-quota-manager stop
cpa-quota-manager start --background
```

Management key adalah nilai asli yang Anda pakai untuk masuk ke panel CLIProxyAPI, bukan hash di `config.yaml`.

## Perintah PowerShell

| Keperluan | Perintah |
|---|---|
| Build | `.\scripts\build-windows.ps1 [-Version 1.0.0] [-Arm64] [-SkipTests]` |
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
| `process.mode` | `standalone` | `managed`: jalankan CLIProxyAPI bila belum berjalan |
| `process.executable_path` | kosong | Wajib untuk mode `managed`. Path lengkap di drive lokal |
| `process.stop_managed_process_on_exit` | `false` | Hentikan CLIProxyAPI yang dijalankan program ini saat berhenti |
| `dashboard.enabled` | `false` | Jalankan dashboard bersama mesin |
| `dashboard.port` | `8318` | Port dashboard, hanya di loopback |
| `storage.retention_days` | `90` | Lama riwayat disimpan |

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

Mesin pemantau harus sedang berjalan.

## Autostart

`cpa-quota-manager autostart enable` membuat task **CPA Quota Manager** di Task Scheduler: berjalan saat Anda login, tanpa hak administrator, tanpa batas waktu. Bila kebijakan komputer melarangnya, program memakai kunci registry `Run` milik user. Jendela konsol bisa berkedip sesaat ketika login.

Jalankan dari `.exe` yang sudah terpasang, sebab task menyimpan lokasi file tersebut.

## Data dan privasi

Di folder konfigurasi:

- `data\quota.db`: status akun, riwayat pemakaian, dan log audit (SQLite).
- log berputar, maksimal 3 file @ 5 MB, dengan rahasia disamarkan.

Alamat email akun ikut tersimpan di database agar daftar akun mudah dibaca. Program hanya menghubungi CLIProxyAPI; permintaan kuota ke Anthropic diteruskan oleh CLIProxyAPI. Tidak ada telemetri.

## Batasan

- Permintaan yang sedang berjalan pada akun yang baru dinonaktifkan tetap selesai di akun itu. Sesi **tidak** dipindahkan.
- Bila *session affinity* CLIProxyAPI diatur agar jarang berpindah, sesi yang terikat ke akun nonaktif dapat menerima galat sampai ikatannya dilepas.
- Endpoint pemakaian Claude tidak didokumentasikan secara publik dan dapat berubah. Bila formatnya berubah, status menjadi *Unknown* atau *Error* dan akun tidak diubah.
- Pemakaian diperiksa berkala, jadi batas bisa terlewati sedikit di antara dua pemeriksaan.

## Pengembangan

```powershell
go test ./...
go run ./tests/mockcpa      # CLIProxyAPI tiruan di 127.0.0.1:18317, key: mock-management
```

Tes hanya memakai akun dan respons tiruan.

| Folder | Isi |
|---|---|
| `internal/rotation` | State machine akun |
| `internal/quota` | Pembacaan dan evaluasi kuota |
| `internal/cliproxy` | Satu-satunya tempat yang mengenal Management API |
| `internal/process` | Mode `managed` |
| `internal/scheduler`, `internal/storage` | Jadwal pemeriksaan, SQLite |
| `internal/cli`, `internal/web`, `web` | CLI dan dashboard |

Dokumen lain: [pemecahan masalah](docs/TROUBLESHOOTING.md) dan [integrasi dengan CLIProxyAPI](docs/INTEGRATION.md).
