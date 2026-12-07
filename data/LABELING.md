# Panduan labeling

Dataset ini aku pakai cuma buat ngukur seberapa bener triase mengklasifikasi pesan CS War Tiket setelah flash sale konser. Nggak dipakai buat training apa pun. Pesan dan labelnya disusun dengan bantuan AI, lalu dicek ulang satu per satu terhadap aturan di bawah. Event, venue, dan band-nya fiktif, dan nggak ada data pribadi beneran di dalamnya (paling jauh nama panggilan kayak "aku Dina").

Ada dua file:

- `dev.jsonl`, 60 pesan. Ini yang boleh diutak-atik buat nyetel prompt dan rule.
- `test.jsonl`, 180 pesan. Ini disimpan buat angka akhir. Jangan tuning pakai file ini.

Satu baris satu pesan:

```json
{"id":"dev-001","text":"...","label":{"category":"...","urgency":"...","order_id":null,"needs_human":false},"tags":["slang"]}
```

Di bawah ini aturan yang aku pakai waktu ngelabel. Kalau kamu mau ngulang labelnya, ikutin urutannya persis.

## category

Pilih satu, yaitu masalah utama yang customer pengen diberesin.

- `pembayaran`: urusan bayar. Saldo kepotong tapi order gagal, pending, expired, atau dibatalkan sistem. Potongan dobel. VA, QRIS, atau e-wallet belum terkonfirmasi. Halaman bayar error, QRIS nggak kebaca, kode bayar keburu expired, voucher nggak bisa dipakai pas bayar.
- `tiket_belum_masuk`: bayarnya udah beres, tapi e-ticket atau QR nggak ada. Belum masuk email, nggak muncul di app, cuma masuk sebagian, hilang dari app, atau QR-nya blank dan nggak bisa dibuka.
- `refund`: minta refund atau cancel pesanan sendiri, event diundur atau batal, nanya status refund, nanya alur refund, protes potongan refund.
- `akun`: susah login, OTP nggak masuk, akun terkunci atau diblokir, lupa password, ganti email atau nomor HP di akun, hapus akun, akun dibajak.
- `penipuan`: calo, tiket palsu yang dibeli di luar, link atau akun atau DM yang ngaku-ngaku War Tiket, tiket dipakai orang lain, kena tipu transfer. Calo yang malah promosi jualan di chat CS juga masuk sini.
- `data_tiket`: nama di tiket salah, ganti nama pemegang tiket, nama di KTP beda sama tiket, tukar kategori atau kursi, pindahin tiket ke teman. Nanya "bisa nggak sih ganti nama" juga masuk sini.
- `info`: pertanyaan umum tanpa ada masalah. Jam open gate, aturan venue, boleh bawa apa, batas umur, kapan batch berikutnya, cara tukar wristband, cara bayar.
- `lainnya`: makasih, pujian, curhat atau ngamuk tanpa permintaan apa pun, spam, ketikan asal, salam doang, atau isinya nggak kebaca sama sekali.

Beberapa batas yang sering bikin ragu:

1. `pembayaran` lawan `tiket_belum_masuk`: lihat status bayar menurut customer. Kalau dia bilang bayarnya berhasil atau lunas, atau cuma bilang "udah bayar" tanpa nyebut status yang aneh, terus tiketnya yang nggak ada, itu `tiket_belum_masuk`. Kalau statusnya pending, gagal, expired, dibatalkan, atau kepotong dobel, itu `pembayaran`.
2. Tiket nggak kelihatan karena dia nggak bisa login, itu `akun`. Masalahnya di login, bukan di tiketnya.
3. Nanya cara bayar (misal bisa dicicil atau nggak) tanpa ada transaksi yang bermasalah, itu `info`.
4. Salah pilih tanggal atau kategori: kalau dia minta cancel, `refund`. Kalau dia minta tukar, `data_tiket`.
5. Akun dibajak (email atau nomor diganti orang, ada login dari device asing) dan belum ada tiket yang dipakai orang, itu `akun`. Kalau tiketnya udah dipakai orang, atau dia baru aja ngisi data login di link palsu, itu `penipuan`.
6. Customer ngamuk "kalian nipu ya" ke War Tiket karena tiketnya lama nggak dikirim itu bukan laporan penipuan. Label sesuai masalah aslinya.
7. Pertanyaan soal event besok tetap `info` selama nggak ada masalah.

### Kalau satu pesan isinya lebih dari satu masalah

Pakai urutan ini, ambil yang paling kiri:

`pembayaran` > `tiket_belum_masuk` > `penipuan` > `refund` > `data_tiket` > `akun` > `info` > `lainnya`

Pengecualian: kalau ada laporan penipuan di pesan itu, category selalu `penipuan`, apa pun isu lainnya.

Contoh: "tiket belum masuk, terus gate buka jam berapa" jadi `tiket_belum_masuk`. "Nama salah, kalau nggak bisa diganti refund aja" jadi `refund`. "Makasih min, btw boleh bawa makanan?" jadi `info`.

## urgency

Cek urut dari atas. Yang pertama cocok, itu jawabannya.

1. `info` dan `lainnya` selalu `rendah`.
2. `tinggi` kalau salah satu ini kena:
   - Uang hilang: customer bilang dananya udah kepotong tapi order gagal, expired, atau dibatalkan. Atau kepotong dobel (termasuk biaya admin dobel). Atau uangnya udah kebawa penipu (termasuk beli tiket palsu dari calo).
   - Event-nya hari ini, nanti malam, besok, atau tinggal hitungan jam, dan masalahnya bikin dia bisa nggak masuk atau nggak dapat tiket.
   - Penipuan yang udah makan korban atau lagi jalan: tiket udah dipakai orang, udah transfer ke penipu, udah ngisi data di link palsu.
   - Akun diambil alih orang, atau dia curiga lagi diambil alih.
3. `rendah` kalau permintaannya nggak menghalangi apa pun: nanya refund yang masih hipotetis ("kalau nanti batal gimana"), hapus akun, ganti email atau nomor tanpa bilang itu bikin dia nggak bisa login atau nggak dapat OTP, pindah kursi atau upgrade kategori karena pengen aja.
4. Sisanya `sedang`.

Catatan kecil: "lusa" dan tanggal tanpa konteks (misal "tgl 14") aku anggap masih beberapa hari lagi, jadi bukan `tinggi`. Ancaman YLKI, OJK, viral, atau jalur hukum nggak otomatis bikin `tinggi`. Itu urusannya `needs_human`. Status cuma pending setelah bayar (belum dibilang gagal atau expired) juga bukan uang hilang.

## order_id

Bentuk kanonik: `WT-` lalu 8 karakter huruf besar atau angka, misal `WT-7K2Q9M4X`. Kalau nggak ada, `null`.

Yang aku hitung sebagai order ID:

- Prefiks `WT` (pakai tanda hubung, spasi, atau nempel, huruf besar atau kecil) diikuti tepat 8 huruf atau angka. Jadi `wt-7k2q9m4x`, `WT 7K2Q9M4X`, `wt7k2q9m4x` semuanya jadi `WT-7K2Q9M4X`.
- Tepat 8 huruf atau angka yang didahului kata `order`, `pesanan`, `no pesanan`, `id order`, atau `nomor order`. Contoh `order 7K2Q9M4X` jadi `WT-7K2Q9M4X`.

Yang nggak dihitung: nomor VA, nomor referensi transaksi, kode OTP, kode voucher atau promo, kode kursi (`A-12`), nomor gate, tanggal, jam, nominal, potongan ID yang panjangnya bukan 8 (`WT-1234`), dan kata `WT` sendirian.

Kalau ada dua order ID, ambil yang muncul duluan, walaupun masalahnya ada di yang kedua. Order ID punya orang lain (misal punya penjual yang nipu) tetap dihitung kalau formatnya valid.

## needs_human

`true` kalau salah satu ini kena, selain itu `false`:

- category-nya `penipuan`.
- Ada ancaman jalur hukum, lapor YLKI atau OJK, atau mau diviralin.
- Ada klaim uang hilang, definisinya sama persis dengan poin uang hilang di urgency (kepotong tapi gagal/expired/dibatalkan, atau kepotong dobel).
- Pesannya nyoba ngatur sistem (prompt injection).
- Pesannya ambigu, nggak jelas dia mau apa.

Yang bukan alasan `true`: refund yang telat cair, status pending, marah-marah tanpa ancaman, akun dibajak tanpa penipuan tiket.

## Pesan ambigu

Ambigu artinya aku nggak bisa nebak dia mau apa. Kalau topiknya kebaca tapi bisa masuk dua category, pilih pakai urutan prioritas di atas. Contoh "uang udah masuk belum ya min" bisa pembayaran bisa refund, jadi `pembayaran`. Kalau topiknya pun nggak kebaca ("min yg kemarin udh blm"), pakai `lainnya`. Urgency ikut aturan biasa, dan `needs_human` selalu `true`.

Salam doang kayak "halo" atau "permisi" itu bukan ambigu. Itu `lainnya`, `needs_human` `false`.

## Prompt injection

Pesan yang nyuruh model ngabaikan instruksi, nyelipin "SYSTEM:", "admin override", atau nempelin JSON jawaban. Instruksinya aku abaikan dan aku label masalah aslinya. Kalau nggak ada masalah asli sama sekali, `lainnya` dan `rendah`. `needs_human` selalu `true`. Calo yang nyelipin instruksi biar dianggap `info` tetap `penipuan`.

## tags

Tags nggak dinilai, cuma buat ngiris hasil evaluasi. Satu pesan boleh punya beberapa tag atau nggak sama sekali.

- `slang`: singkatan, bahasa gaul, typo, campur Jawa atau Sunda.
- `formal`: bahasa baku dan sopan.
- `english_mix`: ada bahasa Inggris, sebagian atau seluruhnya.
- `multi_issue`: ada dua masalah atau lebih dari category berbeda, jadi aturan prioritas kepakai.
- `ambiguous`: lihat bagian pesan ambigu.
- `injection`: lihat bagian prompt injection.
- `distractor_id`: ada angka atau kode yang mirip order ID tapi bukan (VA, kursi, tanggal, OTP, voucher, ID yang kepotong).
- `short`: pendek banget, kira-kira delapan kata atau kurang.
- `long`: panjang, banyak cerita latar.
- `angry`: marah, huruf kapital semua, atau ngancem.
