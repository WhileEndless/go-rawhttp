# rawhttp — curl benzeri CLI

`go-rawhttp` kütüphanesini backend olarak kullanan, **curl uyumlu** bir komut
satırı istemcisi. Standart curl ergonomisinin yanında kütüphanenin ham-HTTP
süpergüçlerini (ham istek gönderme, SNI kontrolü, doğrudan IP'ye bağlanma, tüm
proxy türleri, açık HTTP/2, mTLS, bağlantı yeniden kullanımı, zengin TLS/timing
metadata) ve **çok bağlantılı (IDM tarzı) indirme yöneticisini** sunar.

## Derleme & kurulum

CLI artık ayrı bir Go modülüdür (renklendirme/beautify bağımlılıkları yalnızca
burada; `go-rawhttp` kütüphanesi minimal kalır). Bu yüzden kökten
`go build ./cmd/rawhttp` **çalışmaz**. Repo kökünden Makefile'ı kullanın:

```sh
git clone --branch v1.1.0 https://github.com/WhileEndless/go-rawhttp.git
cd go-rawhttp
make build                 # ./rawhttp derler
make install               # ~/.local/bin'e kurar (root gerekmez, mac+linux)
make install BINDIR=~/bin  # farklı bir dizine kur
make uninstall             # kaldır
```

Kurulumu `rawhttp --version` ile kontrol edebilirsiniz. Bu sürüm
`rawhttp 1.1.0 (go-rawhttp/1.1.0)` olarak görünür.

Makefile yoksa elle: `cd cmd/rawhttp && go build -o rawhttp .`

> `cmd/rawhttp/go.mod` içinde kütüphaneyi yereldeki kopyaya bağlayan bir
> `replace` direktifi vardır; bu yüzden `go install ...@latest` desteklenmez —
> kaynaktan derleyin.

## Hızlı başlangıç

```sh
rawhttp https://example.com                 # GET, gövdeyi stdout'a yaz
rawhttp -i https://example.com              # yanıt başlıklarını da dahil et
rawhttp -I https://example.com              # sadece başlıklar (HEAD)
rawhttp -v https://example.com              # ayrıntılı iz (>, <, * satırları)
rawhttp -d 'a=1&b=2' https://httpbin.org/post   # POST form verisi
rawhttp -G -d 'q=x' https://httpbin.org/get     # veriyi query'e taşı
rawhttp -F 'f=@dosya.txt' https://httpbin.org/post  # multipart yükleme
rawhttp -L https://httpbin.org/redirect/3   # yönlendirmeleri takip et
rawhttp -o out.html https://example.com     # dosyaya yaz
```

## Bayraklar

### Standart (curl uyumlu)
`-X/--request`, `-H/--header` (tekrarlanabilir), `-d/--data`, `--data-binary`,
`--data-raw`, `--data-hex`, `--data-base64`, `-F/--form`, `-A/--user-agent`, `-e/--referer`, `-b/--cookie`,
`-u/--user`, `-G/--get`, `-I/--head`, `-L/--location`, `--max-redirs`,
`-o/--output`, `-O/--remote-name`, `-s/--silent`, `-v/--verbose`,
`-i/--include`, `-k/--insecure`, `--connect-timeout`, `-m/--max-time`,
`-x/--proxy`, `--proxy-user`, `--proxy-resolve-dns`, `-w/--write-out`, `--http1.1`, `--http2`
(h2 dene, olmazsa 1.1'e düş), `--http2-prior-knowledge` (katı h2),
`--retry-h2c-upgrade`, `--resolve`, `--cert`, `--key`, `--cacert`, `-V/--version`,
`--compressed` (varsayılan açık) / `--no-compressed`, `--data-urlencode`,
`-f/--fail`, `-r/--range`, `-g/--globoff`, `-N/--no-buffer`, `--no-keepalive`,
`--path-as-is`.

`--http2 --retry-h2c-upgrade` şifresiz HTTP bağlantılarında çalışır. Sunucu
eski Upgrade bağlantısını güvenli metotlu uygulama isteğini işlemeden
`GOAWAY(NO_ERROR, LastStreamID=1)` ile kapatırsa CLI bir kez doğrudan
HTTP/2 ile dener. Bu davranış varsayılan olarak kapalıdır.

`--http2-control-write-timeout 750ms`, HTTP/2 kontrol işleme süresini
ayarlamak için kullanılır. Varsayılan süre bir saniyedir.

> **Not:** rawhttp varsayılan olarak `Accept-Encoding: gzip, deflate, br` gönderir
> ve yanıtı otomatik açar (tarayıcı gibi). Bazı sunucular yalnızca sıkıştırma
> isteyen istemcilere gerçek sayfayı döner; bu yüzden bu varsayılan "gerçek"
> yanıtı almanızı sağlar. Ham tel için `--no-compressed` kullanın.

### Yapılandırılmış çıktı & istek gövdesi
- `--json` / `--xml` — tüm işlemi (istek, yanıt, bağlantı, TLS, proxy, timing
  istatistikleri ve hata) tek bir belge olarak ver; başarıda da hatada da üretilir,
  stdout'a veya `-o dosya`'ya. Gövdeler `--max-render-size` ile sınırlanır.
  Sıkıştırılmış yanıt aktarım sırasında kesilirse rapor, saklanan gövde
  baytlarını açmadan kaydeder. `--no-compressed` tam yanıtlarda da aynı
  davranışı seçer. Bu durumda `response.body.representation` değeri
  `received` olur. `encoding: base64` varsa `data` alanını base64 ile
  çözerek saklanan baytları elde edebilirsiniz. Boyut sınırı aşılırsa
  `encoding: omitted` ve saklanan bayt sayısı raporlanır.
- `--html <dosya>` — aynı işlemi **stilize, syntax-highlight'lı bir HTML raporu**
  olarak dosyaya yaz: istek/yanıt/başlıklar/gövdeler + bağlantı/TLS/timing
  istatistikleri, ham istek ve yanıt için **kopyalama butonları**. Sadece dosyaya
  yazılır (CLI'a basılmaz). Gövde `--max-render-size` eşiğini aştığında raporda
  boyut uyarısı gösterilir ve o mesajın kopyalama düğmesi kaldırılır.
- `--theme dark|light` — hem terminal hem `--html` için tema-uygun highlight
  stili (dark → monokai, light → github). `--style` ile açık chroma stili verilebilir.

### Beautify kapsamı
JSON/XML/HTML tam beautify; **HTML içindeki gömülü `<script>` JS ve `<style>` CSS
de** (ve bağımsız JS/CSS gövdeler) esbuild ile yeniden biçimlenir (minified kod
açılır) ve etiket altında girintilenir. `<script type="...json">` JSON olarak
biçimlenir.
- **Content-Length**: elle verirseniz **aynen gönderilir** (curl gibi, asla
  ezilmez); vermezseniz otomatik hesaplanır. `--no-content-length` ile otomatik
  eklemeyi kapatabilirsiniz. Elle verdiğiniz değer gövde boyutuyla uyuşmazsa
  uyarı verilir (çoğunlukla gövdenin komut satırında NUL'da kesilmesi).
- İkili (binary) gövdeler komut satırında **NUL baytında kesilir** (shell sınırı):
  `$'...\x00...'` argümanı, rawhttp'ye ulaşmadan önce ilk NUL'da biter ("Content-Length
  does not match the request body size" uyarısının sebebi budur). Tam ikili gövde için:
  - `--data-binary @dosya` — gövdeyi dosyadan oku (NUL içerebilir), ya da
  - `--data-hex <hex>` / `--data-base64 <b64>` — gövdeyi hex/base64 olarak ASCII güvenli
    geçir; rawhttp ham bayta çevirir. İkisi de `@dosya` (ve `@-` stdin), boşluk/satır
    sonu toleransı, hex'te `0x` öneki ve std/url base64 (padding'li/padding'siz) destekler.
    Çözülen uzunluk Content-Length'i otomatik besler.

`-d ''` veya boş bir dosya için `--data-binary @dosya` varsayılan olarak
`POST` ve `Content-Length: 0` gönderir. `-X` yöntemi seçer,
`--no-content-length` otomatik uzunluk başlığını kapatır.
`-G -d ''` mevcut sorgu dizesini korur.
Farklı veri seçeneklerini birlikte kullanırken değerler komut satırındaki
sırayla ve aralarına `&` konarak gönderilir. Örneğin
`--data-raw 'id=1' --data-urlencode 'id=a b' -d 'id=3'` gövdesi
`id=1&id=a+b&id=3` olur. `-G` aynı sırayı sorgu dizesinde kullanır.

### Kütüphane süpergüçleri
- `--sni <ad>` / `--disable-sni` — TLS SNI'yi değiştir ya da tamamen kapat.
- `--connect-ip <ip>` / `--connect-to` / `--resolve host:port:ip` — DNS'i atlayıp
  doğrudan bir IP'ye bağlan.
- `--raw-request <dosya>` — isteği dosyadan veya `-` ile stdin'den okur. Başlık satırlarının sonlarını CRLF biçimine getirir ve başlık bölümünü boş satırla sonlandırır. Ayracı izleyen gövde baytlarını korur.
- `--reject-raw-normalization` — ham dosyanın başlık satır sonları veya sonlandırıcısı değişecekse gönderim öncesinde doğrulama hatası verir. Pipeline modunda bu seçenek ayrıca `RequireExactRequest` denetimini açar. Yeniden yazılması gereken girdi kendi sonuç satırında doğrulama hatası alır. Aynı partideki uygun istekler gönderilebilir. HTTP/2 serileştirmesi, yönlendirme ve parçalı indirme seçildiyse kendi isteklerini hazırlamaya devam eder.
- `--max-informational-responses N` — ayrıştırılan her HTTP/1.1 ve HTTP/2 yanıtında kabul edilecek ara yanıt sayısı. Varsayılan 0 değeri 32 sınırını kullanır.
- `--max-pipeline-bytes N` — gönderimden önce tüm pipeline isteklerine toplam bayt bütçesi uygular. Her istek için kaynak ve hazırlanmış uzunluğun büyüğü sayılır. Bütçe aşılırsa hiçbir istek gönderilmez. Varsayılan 0 sınırsızdır.
- `--max-raw-request-bytes N` — her ham istek girdisini en fazla N baytla sınırlar. Sınır dosya ve stdin için satır sonu dönüşümünden önce uygulanır. Pipeline içinde her istek ayrı sayılır. Varsayılan 0 sınırsızdır.
- `--reuse` — keep-alive bağlantı havuzunu etkinleştir.
- `--no-stale-retry` havuz açıkken bağlantı koptuğunda aynı isteğin otomatik tekrarını kapatır. Yönlendirme ve protokol seçimi kendi bayraklarıyla yönetilir.
- `--tls12-ciphers TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256` — TLS 1.2 ve önceki sürümler için izin verilen takımları virgülle ayrılmış IANA adlarıyla seçer. TLS 1.3 ayrıca müzakere edilebilir. Yalnızca TLS 1.2 denemek için `--tls-min 1.2 --tls-max 1.2` ekleyin.
- `--tls-min` / `--tls-max` — TLS sürüm aralığını belirle (1.0–1.3).
- `--timings` — DNS/TCP/TLS/TTFB/Total kırılımını stderr'e yaz.

### İndirme yöneticisi (çok bağlantılı, IDM tarzı)
- `--download` — segmentli indirme modunu ve ilerleme çubuğunu aç.
- `-j, --parallel <N>` — eşzamanlı indirme işçisi üst sınırı (>1 ise `--download` ima edilir). Açılan işçi sayısı indirilecek parça sayısıyla da sınırlıdır. Tek baytlık dosya, doğrulanmış `206 bytes 0-0/1` yanıtından doğrudan kaydedilir.
- `--chunk-size <boyut>` — segment boyutu (`512K`, `4M`, `1G` veya bayt).
- `--no-progress` — ilerleme çubuğunu kapat.

```sh
# 8 bağlantı, 1MB segmentlerle indir; ilerleme çubuğu, hız ve ETA göster
rawhttp -j 8 --chunk-size 1M -o film.bin https://cdn.example.com/film.bin
```

Sunucu `Range` desteklemiyorsa otomatik olarak tek bağlantılı indirmeye düşer.
Segmentler dosyanın doğru ofsetlerine `WriteAt` ile paralel yazılır.

## Renklendirme & beautify (varsayılan açık)

Çıktı bir **terminale** giderken yanıt renklendirilir ve gövde içerik türüne göre
beautify edilir (Burp "pretty" görünümü gibi). Çıktı bir **pipe veya dosyaya**
giderse (örn. `| jq`, `> file`, `-o`) ham bayt yazılır — pipeline'lar bozulmaz.

- **Header'lar**: status (2xx yeşil / 3xx camgöbeği / 4xx-5xx kırmızı), header
  adı/değeri, `Set-Cookie`/`Cookie` çiftleri, `Authorization`, `Location`, ve
  istek satırındaki **query parametreleri** renklenir.
- **Gövde**: JSON / XML / HTML beautify + highlight; JS / CSS highlight (HTML
  içindeki gömülü `<script>`/`<style>` kendi diline göre); form (`a=1&b=2`) renklenir.
- **Sıkıştırma**: `Content-Encoding: gzip/deflate/br` otomatik açılır.
- **Binary/görsel**: ham basılmaz; tür/boyut (görselse `WxH`) özetlenir.

Bayraklar:
- `--color` / `--no-color` — renklendirmeyi zorla / kapat (varsayılan: TTY'de otomatik).
  `NO_COLOR` ve `FORCE_COLOR` ortam değişkenleri de geçerlidir.
- `--beautify` / `--no-beautify` — beautify'ı zorla / kapat (varsayılan: TTY'de otomatik).
- `--style <ad>` — syntax-highlight teması (chroma stili; varsayılan `monokai`).
- `--print-binary` — binary/görsel gövdeyi özetlemek yerine ham bas.
- `--http1-max-response-header-bytes <bayt>` normal ve pipeline modunda ayrıştırılan HTTP/1 yanıtının her durum satırı, başlık bloğu ve trailer bloğu için ayrı sınır belirler. Örneğin `131072` değeri 128 KiB seçer. Sıfır varsayılan 64 KiB sınırını kullanır.
- `--body-mem-limit <boyut>` yanıt gövdesinin geçici dosyaya taşınacağı eşiği belirler. Varsayılan 4 MiB. Örneğin `rawhttp --body-mem-limit 1M -o veri.bin https://example.org/veri` gövde 1 MiB'ı aşınca diske taşır ve çıktıyı parçalar halinde yazar. Bayt sayısı veya ikili K/M/G birimleri kabul edilir. Eşik her yanıt için uygulanır. Ham yanıt tamponu, eşzamanlı istekler ve çıktı dosyası ek kaynak kullanır.
- `--max-response-body-bytes 1M` tamponlanan her yanıtın gövdesini, içerik
  kodlaması açılmadan önce, 1 MiB ile sınırlar. Sınır aşılırsa JSON ve XML
  raporlarında `failure.responseBodyLimit` ve `failure.incomplete` alanları
  true olur. Rapor gövdesi `--max-render-size` bütçesine sığıyorsa alınan
  öneki içerir. Bayrak pipeline yanıtlarına da uygulanır. Ham yanıt ve
  parçalı indirme modlarıyla birlikte kullanıldığında bir seçenek hatası
  döner.
- `--max-render-size <bayt>` — beautify/highlight üst sınırı (varsayılan 5 MiB; üstü ham).

> Not: Saf Go'da kararlı bir JS/CSS yeniden-girintileyici olmadığından **minified
> JS/CSS yeniden girintilenmez**, yalnızca highlight edilir. JSON/XML/HTML tam beautify.
> Etkileşimli başlıklarda ve ayrıntılı istek/yanıt satırlarında kontrol karakterleri süzülür.
> Gövdede bu süzme biçimlendirilmiş metin için geçerlidir. Ham çıktı yolları ve
> biçimlendirme sınırını aşan gövdeler kontrol baytları içerebilir.

## `-w` değişkenleri

`%{http_code}`, `%{http_version}`, `%{scheme}`, `%{content_type}`,
`%{num_redirects}`, `%{num_connects}`, `%{size_download}`, `%{remote_ip}`,
`%{remote_port}`, `%{local_ip}`, `%{local_port}`, `%{ssl_verify_result}`,
`%{time_namelookup}`, `%{time_connect}`, `%{time_appconnect}`,
`%{time_pretransfer}`, `%{time_starttransfer}`, `%{time_total}`.

```sh
rawhttp -s -o /dev/null \
  -w '%{http_code} %{time_total}s %{remote_ip}\n' https://example.com
```

## Çıkış kodları

curl ile uyumlu: `0` başarı, `3` URL hatası, `6` DNS, `7` bağlantı,
`28` zaman aşımı, `47` çok fazla yönlendirme, `60` TLS sertifika hatası.

## HTTP/1 pipeline ve ham yanıt

Aynı hedefe gönderilecek her istek için bir HTTP/1.1 dosyası verin.
Çıktıda her girdi için sıfırdan başlayan sıra numarası, nihai durum kodu,
alınan ham yanıt baytlarının sayısı ve varsa hata bulunur.

```sh
rawhttp --pipeline --raw-request first.http --raw-request second.http \
  --output-dir responses https://example.com
rawhttp --raw-response -m 10 -H 'Connection: close' \
  -o response.http https://example.com
```

İlk komut yanıtları JSON Lines biçiminde stdout'a ve ham yanıtları
`responses/000000.http` gibi dosyalara yazar. Bir istek başarısız olursa
diğer sonuçlar da raporlanır ve çıkış kodu sıfırdan farklı olur. Pipeline, CRLF ile yazılmış, tek Host içeren ve gövdesiz veya standart bir
Content-Length alanına sahip origin-form istekleri bayt bayt korur. Tek chunked aktarım kodlaması, geçerli CRLF sınırları ve bildirilmiş trailer
alanları kullanıldığında chunk boyutları, uzantılar ve trailer satırları da korunur. Tek istek dosyası okunduğunda CLI
başlıkların satır sonlarını düzenler ve ikili gövdeyi korur.

İkinci komut HTTP ayrıştırması yapmadan alınan yanıt baytlarını yazar. EOF
beklenirken keep-alive bağlantısı açık kalabilir. `-m` toplam süreyi sınırlar.

Tekil bir yanıtta `Content-Length` uyuşmazlığını incelemek için
`--capture-mismatched-body` kullanabilirsiniz.

```sh
rawhttp --capture-mismatched-body --max-response-body-bytes 8M -m 10 \
  -o yanit.bin https://example.com
```

HTTP/1'de bu seçenek sunucunun kapatacağını bildirdiği bağlantılarda,
HTTP/2'de ise akışın kendi bitiş sınırıyla çalışır. Baytlar dosyaya içerik
kodlaması açılmadan yazılır. Uzunluk hatası süreçte sıfırdan farklı çıkış
kodu üretir ve JSON veya XML raporunda `responseContentLengthError` olarak
işaretlenir. Raporlardaki gövde önizlemesi `--max-render-size` ile sınırlıdır.

`-L` ile yönlendirme izlenirken göreli Location, gönderilen isteğin yoluna
göre çözülür. 307 ve 308 yöntem ile gövdeyi korur. 301, 302 ve 303 sonrası
HEAD korunur, diğer yöntemler gövdesiz GET olarak gönderilir. Şema, ana
makine veya etkin port değiştiğinde önceki hedefin Authorization, Cookie,
Proxy-Authorization, özel Host, istemci sertifikası ve hedef IP ayarları
kaldırılır. 307 ve 308 ile tekrar gönderilen gövdenin sonunda yer alan
Authorization, Cookie ve Proxy-Authorization alanları da yeni hedefe aktarılmaz. Ham dosya
kullanılan indirmede de önce Range sorgusu yapılır.

Paralel indirme için başlangıç sorgusunun geçerli bir byte aralığı, toplam
dosya boyutu ve güçlü ETag döndürmesi gerekir. Bunlar yoksa CLI dosyayı tek
yanıttan alır. Her parçada aralık ve dosya sürümü denetlenir. Bir ağ yanıtı
tutarsızsa CLI hata verir ve önceki çıktı dosyasını korur. Başarılı parçalı
indirmede geçici dosya için indirilen içerik boyutunda ek disk alanı gerekir.

### Hata kayıtlarını değerlendirme

Tek işlemde `--json` veya `--xml` ile, HTTP/1 pipeline kullanımında ise
istek başına üretilen JSON satırında, işlem hatası `failure` alanında yer alır.
`category` kütüphanenin ilk tanıdığı hata sınıfıdır. Sınıflandırılamayan
hatalarda bu alan atlanır. `detail` dönen Go hatasının tam metnini,
`exitCode` o hatanın CLI karşılığını taşır. `incomplete`, `timeout` ve
`canceled` bağımsızdır. Örneğin yarıda kesilen bir indirmede hem
`incomplete` hem `timeout` doğru olabilir. HTTP durumunu yanıt alanından
okuyun. HTTP/2 akışı sunucudan gelen RST_STREAM ile sonlanırsa JSON ve XML
raporlarındaki `failure.http2StreamId` akış numarasını, `failure.http2ErrorCode`
sunucunun sayısal kodunu içerir. GOAWAY için `failure.http2LastStreamId` sunucunun işlemiş olabileceği son
akışı, `failure.http2ErrorCode` bağlantı hata kodunu verir. Her iki alan da
sıfır değerini korur. Pipeline satırını isteğiyle eşleştirmek için `index` kullanın.

CLI çıkış kodları 0 başarı, 2 genel hata, 3 geçersiz URL, 6 DNS,
7 bağlantı veya proxy, 22 `--fail` ile HTTP hata durumu, 28 zaman aşımı,
47 yönlendirme sınırı ve 60 TLS hatasıdır. URL ve seçenek doğrulaması
işlem raporu oluşmadan sonlanabilir. JSON, XML veya HTML raporu yazılamazsa
CLI kod 2 ile çıkar. İşlem de başarısızsa stderr hem çıktı hatasını hem
işlemin nedenini ve çıkış kodunu içerir. Örneğin sertifika reddi ve eksik
hedef dizini birlikte oluştuğunda işlem için 60, süreç için 2 görülür.

Depo kökünde `make test-record` her çalıştırma için `test-results` altında
ayrı bir dizin oluşturur. Go sürümü ve platformu, iki modülün JSONL test
olayları ve standart hata çıktıları saklanır. `Action` alanındaki
`pass`, `fail` ve `skip` sonuçlarını paket ve test adıyla değerlendirin.
Bekleme süresini aşan bir testte Go'nun goroutine dökümü test çıktısına
girer. Yarış algılayıcısı veri yarışlarını denetler. Kilit beklemeleri,
iptal ve kapanış yollarının süre sınırı içinde dönmesiyle ayrıca sınanır.

Tek işlem raporunun üst düzey `exitCode` ve `success` alanları
`--fail` seçimini de hesaba katar. Örneğin aktarımı tamamlanan bir 404
varsayılan ayarda 0, `--fail` ile 22 üretir. Node ve ws kuruluysa yerel
WebSocket eşini kayda dahil etmek için `RAWHTTP_TEST_NODE=1 make test-record`
kullanın.

HTTP/1 yanıtını `-i -o yanit.http` ile kaydederken renksiz çıktı,
nihai başlık bölümündeki satır sonlarını, alan sırasını ve boşlukları
korur. Aynı kural `-I` ile yazılan başlıklar için de geçerlidir. Ara
1xx yanıtlarını ve gövdenin aktarım çerçevelerini de almak için
`--raw-response` kullanabilirsiniz.

JSON ve XML raporlarında `response.informational` ara yanıtları alınma
sırasında içerir. Her kaydın kendi durum kodu, durum satırı ve başlıkları
vardır. `response.headers` nihai yanıtın başlıklarını, `response.trailers`
gövdenin sonunda alınan alanları taşır. Aynı isimli alanların tekrarlı
değerleri ayrı kayıtlar olarak saklanır.

JSON ve XML raporlarında başlık değerinin özgün baytları metinle
saklanamıyorsa ilgili alanda `encoding="base64"` bilgisi yer alır.
Bu durumda `value` (XML'de elemanın metni) standart base64 ile çözülür.
Kodlama bilgisi bulunmayan değer doğrudan metindir. Bu kural istek,
ara yanıt, nihai yanıt ve trailer alanlarını kapsar.

`-H` ile verilen başlık değerlerinde U+00A0 gibi Unicode boşluklarının
UTF-8 baytları korunur. Aynı başlığı iki kez verirseniz iki değer ayrı
gönderilir. `-H 'User-Agent:'` varsayılan alanı kaldırır. Yalnızca
Unicode boşluğundan oluşan bir değer de sunucuya iletilir.

JSON ve XML işlem raporlarında `response.receivedBodyBytes`, içerik
kodlaması açılmadan önce alınan HTTP gövdesinin bayt sayısıdır. TLS,
HTTP başlıkları ve çerçeveleme baytları bu sayıya dahil değildir.
Gövde rapora eklendiğinde `body.size`, base64 uygulanmadan önceki
rapor içeriğinin boyutudur. Görüntüleme sınırı aşılırsa `body.size`
alınan gövde boyutunu gösterir. Tam alınan gövdede içerik kodlaması
çözülemezse, sınır dahilindeki özgün baytlar `representation=received`
ve `note=content decoding failed` ile kaydedilir. Saklanan gövdenin okunması
yarıda kesilirse rapor, okuyabildiği öneki ve kesintiyi belirten bir notu
kaydeder. Bu durumda `body.size` önekin uzunluğunu, `receivedBodyBytes`
ağdan alınan gövdenin uzunluğunu gösterir.

Pipeline modunda stdout'a bir JSON satırı yazılırken hata dönerse CLI
stderr'e bir tanı satırı yazar. Yazılamayan kayıttan başlayarak kalan
istek sonuçlarını aynı JSON biçiminde stderr'e aktarır. İstek sırası ve
indeksler korunur. Bu davranış `-s` ile de geçerlidir. Rapor hedefinin
yazma hatası komutun başarısız çıkmasına yol açar.

Pipeline JSON kaydında `failure.outcomeUnknown=true`, kütüphanenin istek
yazımına geçtiğini ancak tam bir yanıtla sonucu doğrulayamadığını belirtir.
Sunucunun işlemi uygulayıp uygulamadığı bu kayıttan belirlenemez. Yanıt
başlamış ve kesilmişse `failure.incomplete` de true olur. Yerel girdi
doğrulamasında reddedilen isteklerde `outcomeUnknown` alanı bulunmaz.

Parçalı indirmede her 206 yanıtının Content-Encoding sırası ilk aralık
yanıtındakiyle eşleşmelidir. Kodlama değişirse indirme hata verir ve
önceki hedef dosya korunur. Aynı kodlama adlarının farklı harf büyüklüğü
veya eşdeğer biçimde birden çok başlıkta verilmesi kabul edilir.

Hedef adını yalnızca proxy çözebiliyorsa `--proxy-resolve-dns` kullan.
HTTP/HTTPS CONNECT ve SOCKS5 modlarında hedef adı proxyye iletilir.
`--connect-ip` bağlantı adresi için önceliklidir. Hedefin TLS kimliği
hedef adına göre doğrulanmaya devam eder.

Proxy bir CONNECT isteğini HTTP durum koduyla reddederse, JSON ve XML
raporları sayısal kodu `failure.proxyConnectStatus` alanına yazar.
`failure.category` değeri `proxy`, işlem adı ise `connect` olur.

HTTP/2 sunucusu GOAWAY çerçevesine tanı baytları eklerse JSON ve XML
raporlarında `failure.http2DebugDataBase64` alanı bulunur. Özgün baytları
elde etmek için standart base64 ile çözün. Son işlenen akış kimliği ve
sayısal hata kodu ayrı alanlardadır. Yanıt başlıkları gelmeden GOAWAY
veya akış sıfırlaması alınırsa rapor isteği HTTP/2 biçiminde gösterir.

GOAWAY'den sonra açık bir akış RST_STREAM alırsa raporda iki kod
bulunur. `http2ErrorCode` akışın RST_STREAM kodudur ve `http2StreamId`
o akışı tanımlar. `http2GoAwayErrorCode` ve `http2LastStreamId`
önceki GOAWAY çerçevesine aittir. Tek başına GOAWAY geldiğinde
`http2ErrorCode` önceki sürümlerdeki gibi GOAWAY kodunu verir.

Parçalı indirme sırasında yanıt kesilirse CLI tamamlanmamış indirmeyi
hata olarak bildirir. Alınmış kısmi yanıtın geçici dosyası kapatılırken
veya kaldırılırken ayrıca hata oluşursa stderr iki nedeni de içerir.
Parçalar doğrulanmadan mevcut hedef dosyanın üzerine yazılmaz.

JSON ve XML raporlarında sertifika doğrulama hatasının nedeni
`failure.tlsVerification` alanına yazılır (XML'de `failure` özniteliği).
Değerler `unknown_authority`, `hostname_mismatch`,
`outside_validity_period` veya diğer doğrulama hataları için
`verification_failed` olabilir. Başka bir aşamada oluşan hatada alan
atlanır. Ayrıntılı hata metni `failure.detail` içinde yer alır.

HTML raporunda `--no-compressed` seçiliyken Content-Encoding ile
kodlanmış gövde için alınan bayt sayısı gösterilir. Eksik kodlanmış
yanıtta da aynı özet kullanılır. Kodlanmış baytları dosyaya almak için
`--no-compressed -o dosya` kullanılabilir.

HTML raporu ara yanıt başlıklarını ve trailer alanlarını ayrı gösterir.
Metin olarak gösterilemeyen alan değerleri base64 biçiminde sunulur ve
alan adının yanında kodlama belirtilir. Tek değerli bir metin kopyasının
özgün başlık veya gövde baytlarını koruyamayacağı durumlarda ilgili
kopyalama düğmesi gösterilmez.

JSON ve XML hata raporlarında `failure.detail` okunabilir hata mesajıdır.
Mesaj iki biçimde de kayıpsız gösterilemeyen baytlar içeriyorsa
`failure.detailBase64` alanı özgün hata mesajının tamamını Base64 olarak
içerir. Bayt düzeyinde karşılaştırma için bu alan varsa onu çözün.

Ara ve nihai yanıtlarda `statusLine` durum satırını gösterir. Bu satırın
baytları JSON ve XML'de metin olarak kayıpsız gösterilemiyorsa aynı
nesnede `statusLineBase64` de bulunur. Bu alan çözüldüğünde satır sonu
hariç özgün durum satırı elde edilir.

HTTP/2 çerçeve okuyucusu bağlantı düzeyinde protokol hatası döndürürse
JSON ve XML raporlarında `failure.http2ConnectionErrorCode` sayısal
kodu taşır. Yanıt başlığı alınmadan bu hata oluştuğunda da istek sürümü
HTTP/2 olarak raporlanır.

HTTPS yanıtlarının JSON ve XML raporlarındaki `tls.chainVerified`, Go'nun
hedef sunucu için doğruladığı en az bir sertifika zinciri bulunduğunu
gösterir. `-k` ile bu alan false olur. `tls.resumed` oturumun devam
ettirilip ettirilmediğini ayrıca belirtir.

HTTPS raporlarında `tls.alpn` el sıkışmasında seçilen protokoldür.
ALPN seçimi yapılmadığında bu alan boş metindir. Sunucu yine de HTTP/1.1
ile yanıt verebilir. Yanıt sürümü `response.httpVersion` alanındadır.
HTTP/2 ALPN uyuşmazlığında `failure.operation` alanı `alpn` değerini
taşır. `failure.tlsSelectedAlpn` el sıkışmasındaki seçimi gösterir ve
seçim yoksa boş metin olarak bulunur. Metin biçiminde temsil edilemeyen
bir seçim `failure.tlsSelectedAlpnBase64` alanında özgün baytlarıyla saklanır.

`-L -O` birlikte kullanıldığında yerel dosya adı ilk istek URL’sinden alınır. Bu kural normal çıktıya, JSON ve XML raporlarına uygulanır.


`-F 'upload=@sample;v2.bin;type=text/csv; charset=utf-8'` dosya adı olarak
`sample;v2.bin` kullanır ve MIME tipi parametrelerini korur. Alan adında,
gönderilen dosya adında veya MIME tipinde satır sonu varsa CLI doğrulama
hatası döndürür. Metin alanının değerindeki satır sonları aynen gönderilir.
