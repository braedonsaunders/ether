package frontend

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/text/language"

	"github.com/braedonsaunders/ether/internal/core"
)

// In playbackErrorLocaleMatcher order.
var liveTVNetworkDeniedText = [...]string{
	"Live TV playback was blocked by the source plugin’s network policy. Review the plugin’s network permissions or install an updated version.",
	"Die Netzwerkrichtlinie des Quell-Plugins hat die Live-TV-Wiedergabe blockiert. Prüfe die Netzwerkberechtigungen des Plugins oder installiere eine neuere Version.",
	"La política de red del complemento de origen bloqueó la reproducción de TV en directo. Revisa sus permisos de red o instala una versión actualizada.",
	"La politique réseau du module source a bloqué la lecture de la TV en direct. Vérifiez ses autorisations réseau ou installez une version à jour.",
	"La politica di rete del plugin sorgente ha bloccato la riproduzione della TV in diretta. Controlla le autorizzazioni di rete o installa una versione aggiornata.",
	"配信元プラグインのネットワークポリシーにより、ライブTVの再生がブロックされました。プラグインのネットワーク権限を確認するか、最新版をインストールしてください。",
	"소스 플러그인의 네트워크 정책에 따라 라이브 TV 재생이 차단되었습니다. 플러그인의 네트워크 권한을 확인하거나 업데이트된 버전을 설치하세요.",
	"Het netwerkbeleid van de bronplug-in heeft live-tv geblokkeerd. Controleer de netwerktoegang van de plug-in of installeer een bijgewerkte versie.",
	"Nettverkspolicyen til kildeprogramtillegget blokkerte avspilling av direktesendt TV. Sjekk nettverkstillatelsene eller installer en nyere versjon.",
	"Zasady sieciowe wtyczki źródłowej zablokowały odtwarzanie telewizji na żywo. Sprawdź uprawnienia sieciowe wtyczki lub zainstaluj nowszą wersję.",
	"A política de rede do plugin de origem bloqueou a reprodução da TV ao vivo. Revise as permissões de rede do plugin ou instale uma versão atualizada.",
	"Сетевая политика плагина источника заблокировала воспроизведение прямого эфира. Проверьте сетевые разрешения плагина или установите обновлённую версию.",
	"Källinsticksprogrammets nätverkspolicy blockerade uppspelningen av direktsänd tv. Kontrollera nätverksbehörigheterna eller installera en uppdaterad version.",
	"Kaynak eklentisinin ağ politikası canlı TV oynatımını engelledi. Eklentinin ağ izinlerini gözden geçirin veya güncel bir sürüm yükleyin.",
	"Мережева політика плагіна джерела заблокувала відтворення прямого ефіру. Перевірте мережеві дозволи плагіна або встановіть оновлену версію.",
	"来源插件的网络策略阻止了直播电视播放。请检查插件的网络权限，或安装更新版本。",
	"來源外掛程式的網路原則封鎖了直播電視播放。請檢查外掛程式的網路權限，或安裝更新版本。",
	"Kildepluginnets netværkspolitik blokerede afspilning af live-tv. Kontrollér netværkstilladelserne, eller installér en opdateret version.",
	"Lähdelaajennuksen verkkokäytäntö esti suoran TV-lähetyksen toiston. Tarkista laajennuksen verkkokäyttöoikeudet tai asenna uudempi versio.",
	"Síťová politika zdrojového pluginu zablokovala přehrávání živé televize. Zkontrolujte síťová oprávnění pluginu nebo nainstalujte novější verzi.",
}

func LiveTVNetworkDeniedMessage(host string, languages ...string) string {
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	if host != "" {
		return host + " — " + liveTVNetworkDeniedText[locale]
	}
	return liveTVNetworkDeniedText[locale]
}

// In playbackErrorLocaleMatcher order.
var liveTVPlaybackText = [...]struct{ startTimeout, missing, inUse string }{
	{"This channel took too long to start. Try again.", "The provider couldn't find this channel.", "All connections of this TV source are in use. Try again when one is free."},
	{"Dieser Sender hat zu lange zum Starten gebraucht. Versuche es erneut.", "Der Anbieter konnte diesen Sender nicht finden.", "Alle Verbindungen dieser TV-Quelle sind belegt. Versuche es erneut, sobald eine frei ist."},
	{"Este canal tardó demasiado en empezar. Inténtalo de nuevo.", "El proveedor no encontró este canal.", "Todas las conexiones de esta fuente de TV están en uso. Inténtalo de nuevo cuando haya una libre."},
	{"Cette chaîne a mis trop de temps à démarrer. Réessayez.", "Le fournisseur n’a pas trouvé cette chaîne.", "Toutes les connexions de cette source TV sont utilisées. Réessayez quand l’une d’elles sera libre."},
	{"Questo canale ha impiegato troppo tempo ad avviarsi. Riprova.", "Il provider non ha trovato questo canale.", "Tutte le connessioni di questa sorgente TV sono in uso. Riprova quando se ne libera una."},
	{"このチャンネルの再生開始に時間がかかりすぎました。もう一度お試しください。", "配信元でこのチャンネルが見つかりませんでした。", "このTVソースの接続はすべて使用中です。空いてからもう一度お試しください。"},
	{"이 채널을 시작하는 데 시간이 너무 오래 걸렸습니다. 다시 시도하세요.", "제공업체에서 이 채널을 찾을 수 없습니다.", "이 TV 소스의 모든 연결이 사용 중입니다. 연결이 비면 다시 시도하세요."},
	{"Het duurde te lang om dit kanaal te starten. Probeer het opnieuw.", "De aanbieder kon dit kanaal niet vinden.", "Alle verbindingen van deze tv-bron zijn in gebruik. Probeer het opnieuw zodra er een vrij is."},
	{"Det tok for lang tid å starte denne kanalen. Prøv igjen.", "Leverandøren fant ikke denne kanalen.", "Alle tilkoblingene til denne TV-kilden er i bruk. Prøv igjen når en er ledig."},
	{"Uruchomienie tego kanału trwało zbyt długo. Spróbuj ponownie.", "Dostawca nie znalazł tego kanału.", "Wszystkie połączenia tego źródła TV są zajęte. Spróbuj ponownie, gdy któreś się zwolni."},
	{"Este canal demorou muito para começar. Tente novamente.", "O provedor não encontrou este canal.", "Todas as conexões desta fonte de TV estão em uso. Tente novamente quando uma estiver livre."},
	{"Запуск этого канала занял слишком много времени. Попробуйте снова.", "Поставщик не нашёл этот канал.", "Все подключения этого ТВ-источника заняты. Попробуйте снова, когда одно освободится."},
	{"Det tog för lång tid att starta den här kanalen. Försök igen.", "Leverantören kunde inte hitta den här kanalen.", "Alla anslutningar för den här tv-källan används. Försök igen när en är ledig."},
	{"Bu kanalın açılması çok uzun sürdü. Tekrar deneyin.", "Sağlayıcı bu kanalı bulamadı.", "Bu TV kaynağının tüm bağlantıları kullanımda. Biri boşaldığında tekrar deneyin."},
	{"Запуск цього каналу зайняв надто багато часу. Спробуйте ще раз.", "Постачальник не знайшов цей канал.", "Усі підключення цього ТВ-джерела зайняті. Спробуйте ще раз, коли одне звільниться."},
	{"此频道启动时间过长。请重试。", "提供商找不到此频道。", "此电视来源的所有连接都在使用中。请在有空闲连接时重试。"},
	{"此頻道啟動時間過長。請再試一次。", "供應商找不到此頻道。", "此電視來源的所有連線都在使用中。請在有空閒連線時再試一次。"},
	{"Det tog for lang tid at starte denne kanal. Prøv igen.", "Udbyderen kunne ikke finde denne kanal.", "Alle forbindelser til denne tv-kilde er i brug. Prøv igen, når en er ledig."},
	{"Tämän kanavan käynnistyminen kesti liian kauan. Yritä uudelleen.", "Palveluntarjoaja ei löytänyt tätä kanavaa.", "Kaikki tämän TV-lähteen yhteydet ovat käytössä. Yritä uudelleen, kun jokin vapautuu."},
	{"Spuštění tohoto kanálu trvalo příliš dlouho. Zkuste to znovu.", "Poskytovatel tento kanál nenašel.", "Všechna připojení tohoto zdroje TV jsou obsazená. Zkuste to znovu, až se některé uvolní."},
}

// ProviderBusyMessage says why no connection is free: this server's own streams, with
// who watches what where the viewer may know it, the provider's word, or only that it
// refused beside another stream. Without any of these it says what ProviderBusyCode does.
func ProviderBusyMessage(err error, languages ...string) string {
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	var lines *core.ProviderConnectionCapError
	if errors.As(err, &lines) {
		text := providerLinesText[locale]
		switch lines.Taken {
		case core.LinesHere:
			if len(lines.Watching) > 0 {
				return fmt.Sprintf(text.watched, strings.Join(lines.Watching, ", "))
			}
			return fmt.Sprintf(text.here, lines.Max)
		case core.LinesProvider:
			counted := ""
			if lines.Max > 0 {
				counted = fmt.Sprintf(" (%d/%d)", lines.InUse, lines.Max)
			}
			return fmt.Sprintf(text.provider, counted)
		case core.LinesRefused:
			return text.refused
		}
	}
	return liveTVPlaybackText[locale].inUse
}

// In playbackErrorLocaleMatcher order.
var providerLinesText = [...]struct{ here, watched, provider, refused string }{
	{"This server is using every connection of this TV source (%d). Try again when one is free.", "All connections of this TV source are in use: %s. Try again when one is free.", "The TV provider says all its connections are in use%s. Try again when one is free.", "The TV provider refused this channel while another stream was running or had just ended. It may allow only so many at once. Try again in a moment."},
	{"Dieser Server belegt alle Verbindungen dieser TV-Quelle (%d). Versuche es erneut, sobald eine frei ist.", "Alle Verbindungen dieser TV-Quelle sind belegt: %s. Versuche es erneut, sobald eine frei ist.", "Der TV-Anbieter meldet, dass alle seine Verbindungen belegt sind%s. Versuche es erneut, sobald eine frei ist.", "Der TV-Anbieter hat diesen Sender abgelehnt, während ein anderer Stream lief oder gerade beendet war. Vielleicht erlaubt er nur eine begrenzte Anzahl gleichzeitig. Versuche es gleich noch einmal."},
	{"Este servidor está usando todas las conexiones de esta fuente de TV (%d). Inténtalo de nuevo cuando haya una libre.", "Todas las conexiones de esta fuente de TV están en uso: %s. Inténtalo de nuevo cuando haya una libre.", "El proveedor de TV indica que todas sus conexiones están en uso%s. Inténtalo de nuevo cuando haya una libre.", "El proveedor de TV rechazó este canal mientras había otra reproducción en curso o recién terminada. Puede que solo permita un número limitado a la vez. Inténtalo de nuevo en un momento."},
	{"Ce serveur utilise toutes les connexions de cette source TV (%d). Réessayez quand l’une d’elles sera libre.", "Toutes les connexions de cette source TV sont utilisées : %s. Réessayez quand l’une d’elles sera libre.", "Le fournisseur TV indique que toutes ses connexions sont utilisées%s. Réessayez quand l’une d’elles sera libre.", "Le fournisseur TV a refusé cette chaîne alors qu’une autre lecture était en cours ou venait de se terminer. Il n’en autorise peut-être qu’un nombre limité à la fois. Réessayez dans un instant."},
	{"Questo server sta usando tutte le connessioni di questa sorgente TV (%d). Riprova quando se ne libera una.", "Tutte le connessioni di questa sorgente TV sono in uso: %s. Riprova quando se ne libera una.", "Il provider TV segnala che tutte le sue connessioni sono in uso%s. Riprova quando se ne libera una.", "Il provider TV ha rifiutato questo canale mentre un altro streaming era in corso o appena terminato. Forse ne consente solo un numero limitato alla volta. Riprova tra un momento."},
	{"このサーバーがこのTVソースの接続をすべて使用しています（%d）。空いてからもう一度お試しください。", "このTVソースの接続はすべて使用中です: %s。空いてからもう一度お試しください。", "TV配信元によると接続はすべて使用中です%s。空いてからもう一度お試しください。", "ほかの配信が再生中か終了直後に、TV配信元がこのチャンネルを拒否しました。同時に再生できる数が限られている可能性があります。少し待ってからもう一度お試しください。"},
	{"이 서버가 이 TV 소스의 모든 연결을 사용 중입니다(%d). 연결이 비면 다시 시도하세요.", "이 TV 소스의 모든 연결이 사용 중입니다: %s. 연결이 비면 다시 시도하세요.", "TV 제공업체에 따르면 모든 연결이 사용 중입니다%s. 연결이 비면 다시 시도하세요.", "다른 스트림이 재생 중이거나 막 끝난 상태에서 TV 제공업체가 이 채널을 거부했습니다. 동시에 재생할 수 있는 수가 제한되어 있을 수 있습니다. 잠시 후 다시 시도하세요."},
	{"Deze server gebruikt alle verbindingen van deze tv-bron (%d). Probeer het opnieuw zodra er een vrij is.", "Alle verbindingen van deze tv-bron zijn in gebruik: %s. Probeer het opnieuw zodra er een vrij is.", "De tv-aanbieder meldt dat al zijn verbindingen in gebruik zijn%s. Probeer het opnieuw zodra er een vrij is.", "De tv-aanbieder weigerde dit kanaal terwijl een andere stream liep of net was gestopt. Mogelijk zijn er maar een beperkt aantal tegelijk toegestaan. Probeer het zo opnieuw."},
	{"Denne serveren bruker alle tilkoblingene til denne TV-kilden (%d). Prøv igjen når en er ledig.", "Alle tilkoblingene til denne TV-kilden er i bruk: %s. Prøv igjen når en er ledig.", "TV-leverandøren sier at alle tilkoblingene er i bruk%s. Prøv igjen når en er ledig.", "TV-leverandøren avviste denne kanalen mens en annen strøm gikk eller nettopp var avsluttet. Kanskje tillates bare et visst antall samtidig. Prøv igjen om et øyeblikk."},
	{"Ten serwer zajmuje wszystkie połączenia tego źródła TV (%d). Spróbuj ponownie, gdy któreś się zwolni.", "Wszystkie połączenia tego źródła TV są zajęte: %s. Spróbuj ponownie, gdy któreś się zwolni.", "Dostawca TV informuje, że wszystkie jego połączenia są zajęte%s. Spróbuj ponownie, gdy któreś się zwolni.", "Dostawca TV odrzucił ten kanał, gdy inne odtwarzanie trwało lub właśnie się zakończyło. Być może pozwala tylko na ograniczoną liczbę jednocześnie. Spróbuj ponownie za chwilę."},
	{"Este servidor está usando todas as conexões desta fonte de TV (%d). Tente novamente quando uma estiver livre.", "Todas as conexões desta fonte de TV estão em uso: %s. Tente novamente quando uma estiver livre.", "O provedor de TV informa que todas as conexões estão em uso%s. Tente novamente quando uma estiver livre.", "O provedor de TV recusou este canal enquanto outra transmissão estava em andamento ou tinha acabado de terminar. Talvez ele permita apenas um número limitado ao mesmo tempo. Tente novamente em instantes."},
	{"Этот сервер занимает все подключения этого ТВ-источника (%d). Попробуйте снова, когда одно освободится.", "Все подключения этого ТВ-источника заняты: %s. Попробуйте снова, когда одно освободится.", "ТВ-провайдер сообщает, что все его подключения заняты%s. Попробуйте снова, когда одно освободится.", "ТВ-провайдер отклонил этот канал, пока шёл или только что завершился другой просмотр. Возможно, одновременно разрешено лишь ограниченное число. Попробуйте ещё раз чуть позже."},
	{"Den här servern använder alla anslutningar för den här tv-källan (%d). Försök igen när en är ledig.", "Alla anslutningar för den här tv-källan används: %s. Försök igen när en är ledig.", "Tv-leverantören uppger att alla anslutningar används%s. Försök igen när en är ledig.", "Tv-leverantören nekade den här kanalen medan en annan ström pågick eller nyss hade avslutats. Kanske tillåts bara ett begränsat antal samtidigt. Försök igen om en stund."},
	{"Bu sunucu, bu TV kaynağının tüm bağlantılarını kullanıyor (%d). Biri boşaldığında tekrar deneyin.", "Bu TV kaynağının tüm bağlantıları kullanımda: %s. Biri boşaldığında tekrar deneyin.", "TV sağlayıcısı tüm bağlantılarının kullanımda olduğunu bildiriyor%s. Biri boşaldığında tekrar deneyin.", "TV sağlayıcısı, başka bir yayın sürerken veya yeni bitmişken bu kanalı reddetti. Aynı anda yalnızca sınırlı sayıda yayına izin veriyor olabilir. Birazdan tekrar deneyin."},
	{"Цей сервер використовує всі підключення цього ТВ-джерела (%d). Спробуйте ще раз, коли одне звільниться.", "Усі підключення цього ТВ-джерела зайняті: %s. Спробуйте ще раз, коли одне звільниться.", "ТВ-провайдер повідомляє, що всі його підключення зайняті%s. Спробуйте ще раз, коли одне звільниться.", "ТВ-провайдер відхилив цей канал, поки тривав або щойно завершився інший перегляд. Можливо, одночасно дозволено лише обмежену кількість. Спробуйте ще раз за мить."},
	{"此服务器正在使用此电视来源的所有连接（%d）。请在有空闲连接时重试。", "此电视来源的所有连接都在使用中：%s。请在有空闲连接时重试。", "电视提供商表示其所有连接都在使用中%s。请在有空闲连接时重试。", "在另一个播放正在进行或刚结束时，电视提供商拒绝了此频道。它可能只允许有限数量的同时播放。请稍后重试。"},
	{"此伺服器正在使用此電視來源的所有連線（%d）。請在有空閒連線時再試一次。", "此電視來源的所有連線都在使用中：%s。請在有空閒連線時再試一次。", "電視供應商表示其所有連線都在使用中%s。請在有空閒連線時再試一次。", "在另一個播放正在進行或剛結束時，電視供應商拒絕了此頻道。它可能只允許有限數量的同時播放。請稍後再試。"},
	{"Denne server bruger alle forbindelser til denne tv-kilde (%d). Prøv igen, når en er ledig.", "Alle forbindelser til denne tv-kilde er i brug: %s. Prøv igen, når en er ledig.", "Tv-udbyderen oplyser, at alle forbindelser er i brug%s. Prøv igen, når en er ledig.", "Tv-udbyderen afviste denne kanal, mens en anden stream kørte eller lige var stoppet. Måske er kun et begrænset antal tilladt ad gangen. Prøv igen om lidt."},
	{"Tämä palvelin käyttää kaikkia tämän TV-lähteen yhteyksiä (%d). Yritä uudelleen, kun jokin vapautuu.", "Kaikki tämän TV-lähteen yhteydet ovat käytössä: %s. Yritä uudelleen, kun jokin vapautuu.", "TV-palveluntarjoajan mukaan kaikki yhteydet ovat käytössä%s. Yritä uudelleen, kun jokin vapautuu.", "TV-palveluntarjoaja hylkäsi tämän kanavan, kun toinen suoratoisto oli käynnissä tai juuri päättynyt. Se saattaa sallia vain rajallisen määrän kerrallaan. Yritä hetken kuluttua uudelleen."},
	{"Tento server využívá všechna připojení tohoto zdroje TV (%d). Zkuste to znovu, až se některé uvolní.", "Všechna připojení tohoto zdroje TV jsou obsazená: %s. Zkuste to znovu, až se některé uvolní.", "Poskytovatel TV uvádí, že všechna jeho připojení jsou obsazená%s. Zkuste to znovu, až se některé uvolní.", "Poskytovatel TV tento kanál odmítl, zatímco běželo nebo právě skončilo jiné přehrávání. Možná jich povoluje jen omezený počet najednou. Zkuste to za chvíli znovu."},
}

// In playbackErrorLocaleMatcher order.
var scheduledLiveTVText = [...]struct{ noProgramme, startFailed, workerUnavailable string }{
	{"Nothing is scheduled on this channel right now.", "The programme on this channel couldn’t start.", "The server that plays Live TV is unavailable."},
	{"Auf diesem Sender läuft gerade keine geplante Sendung.", "Die Sendung auf diesem Sender konnte nicht gestartet werden.", "Der Server für Live-TV ist nicht verfügbar."},
	{"Ahora mismo no hay nada programado en este canal.", "No se pudo iniciar el programa de este canal.", "El servidor de TV en directo no está disponible."},
	{"Aucun programme n’est prévu sur cette chaîne pour le moment.", "Le programme de cette chaîne n’a pas pu démarrer.", "Le serveur de TV en direct est indisponible."},
	{"In questo momento non è in programma nulla su questo canale.", "Non è stato possibile avviare il programma su questo canale.", "Il server della TV in diretta non è disponibile."},
	{"現在、このチャンネルに番組の予定はありません。", "このチャンネルの番組を再生できませんでした。", "ライブTVを配信するサーバーに接続できません。"},
	{"현재 이 채널에 예정된 프로그램이 없습니다.", "이 채널의 프로그램을 시작할 수 없습니다.", "실시간 TV 서버를 사용할 수 없습니다."},
	{"Er staat op dit moment niets gepland op dit kanaal.", "Het programma op dit kanaal kon niet starten.", "De server voor live-tv is niet beschikbaar."},
	{"Det er ikke planlagt noe på denne kanalen akkurat nå.", "Programmet på denne kanalen kunne ikke starte.", "Serveren for direktesendt TV er utilgjengelig."},
	{"Na tym kanale nie ma teraz zaplanowanego programu.", "Nie udało się uruchomić programu na tym kanale.", "Serwer telewizji na żywo jest niedostępny."},
	{"Não há nada programado neste canal no momento.", "Não foi possível iniciar o programa deste canal.", "O servidor de TV ao vivo está indisponível."},
	{"На этом канале сейчас ничего не запланировано.", "Не удалось запустить передачу на этом канале.", "Сервер прямого эфира недоступен."},
	{"Inget är schemalagt på den här kanalen just nu.", "Programmet på den här kanalen kunde inte starta.", "Servern för direktsänd tv är inte tillgänglig."},
	{"Şu anda bu kanalda planlanmış bir yayın yok.", "Bu kanaldaki program başlatılamadı.", "Canlı TV sunucusu kullanılamıyor."},
	{"На цьому каналі зараз нічого не заплановано.", "Не вдалося запустити програму на цьому каналі.", "Сервер прямого ефіру недоступний."},
	{"此频道目前没有节目安排。", "此频道的节目无法开始播放。", "直播电视服务器暂不可用。"},
	{"此頻道目前沒有節目安排。", "此頻道的節目無法開始播放。", "直播電視伺服器目前無法使用。"},
	{"Der er ikke planlagt noget på denne kanal lige nu.", "Programmet på denne kanal kunne ikke starte.", "Serveren til live-tv er ikke tilgængelig."},
	{"Tälle kanavalle ei ole juuri nyt ohjelmaa.", "Tämän kanavan ohjelmaa ei voitu käynnistää.", "Suoran TV-lähetyksen palvelin ei ole käytettävissä."},
	{"Na tomto kanálu teď není naplánovaný žádný pořad.", "Pořad na tomto kanálu se nepodařilo spustit.", "Server pro živou televizi není dostupný."},
}

// In playbackErrorLocaleMatcher order.
var liveTVGuideFallbackText = [...]struct{ noGuide, unavailable string }{
	{"No guide information", "This channel is unavailable right now."},
	{"Keine Programminformationen", "Dieser Sender ist zurzeit nicht verfügbar."},
	{"Sin información de programación", "Este canal no está disponible en este momento."},
	{"Aucune information sur les programmes", "Cette chaîne est indisponible pour le moment."},
	{"Nessuna informazione sulla programmazione", "Questo canale non è disponibile al momento."},
	{"番組情報がありません", "このチャンネルは現在視聴できません。"},
	{"편성 정보 없음", "지금은 이 채널을 시청할 수 없습니다."},
	{"Geen programmagidsinformatie", "Dit kanaal is momenteel niet beschikbaar."},
	{"Ingen programinformasjon", "Denne kanalen er ikke tilgjengelig akkurat nå."},
	{"Brak informacji o programie", "Ten kanał jest teraz niedostępny."},
	{"Sem informações de programação", "Este canal está indisponível no momento."},
	{"Нет информации о передачах", "Этот канал сейчас недоступен."},
	{"Ingen programinformation", "Den här kanalen är inte tillgänglig just nu."},
	{"Yayın bilgisi yok", "Bu kanal şu anda kullanılamıyor."},
	{"Немає інформації про програми", "Цей канал зараз недоступний."},
	{"没有节目预告", "此频道暂不可用。"},
	{"沒有節目資訊", "此頻道目前無法使用。"},
	{"Ingen programinformation", "Denne kanal er ikke tilgængelig lige nu."},
	{"Ei ohjelmatietoja", "Tämä kanava ei ole juuri nyt käytettävissä."},
	{"Bez informací o pořadech", "Tento kanál právě není dostupný."},
}

func LiveTVNoGuideMessage(languages ...string) string {
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	return liveTVGuideFallbackText[locale].noGuide
}

func LiveTVChannelUnavailableMessage(languages ...string) string {
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	return liveTVGuideFallbackText[locale].unavailable
}

// ProviderBusyCode is a channel whose provider has no connection left for it.
const ProviderBusyCode = "provider_busy"

func LiveTVPlaybackMessage(code, stage string, languages ...string) string {
	switch {
	case code == "no_current_programme":
		_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
		return scheduledLiveTVText[locale].noProgramme
	case code == "programme_could_not_start":
		_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
		return scheduledLiveTVText[locale].startFailed
	case code == "live_tv_worker_unavailable":
		_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
		return scheduledLiveTVText[locale].workerUnavailable
	case code == "timeout" && stage == "owned_start":
		_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
		return liveTVPlaybackText[locale].startTimeout
	case code == "provider_channel_missing":
		_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
		return liveTVPlaybackText[locale].missing
	case code == ProviderBusyCode:
		_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
		return liveTVPlaybackText[locale].inUse
	default:
		return ""
	}
}

// Owner-facing only, in playbackErrorLocaleMatcher order: a public playback
// host the owner allows for one source with its Playback CDN domains.
var liveTVPlaybackCDNDeniedText = [...]string{
	"This channel plays from an address its source doesn't allow yet. To allow it, add it to Playback CDN domains in this source's settings.",
	"Dieser Sender wird von einer Adresse abgespielt, die seine Quelle noch nicht erlaubt. Füge sie in den Einstellungen dieser Quelle unter „CDN-Domains für die Wiedergabe“ hinzu, um sie zu erlauben.",
	"Este canal se reproduce desde una dirección que su fuente aún no permite. Para permitirla, añádela a «Dominios CDN de reproducción» en los ajustes de esta fuente.",
	"Cette chaîne est lue depuis une adresse que sa source n’autorise pas encore. Pour l’autoriser, ajoutez-la à « Domaines CDN de lecture » dans les réglages de cette source.",
	"Questo canale viene riprodotto da un indirizzo che la sua sorgente non consente ancora. Per consentirlo, aggiungilo a «Domini CDN per la riproduzione» nelle impostazioni di questa sorgente.",
	"このチャンネルは、ソースでまだ許可されていないアドレスから再生されます。許可するには、このソースの設定の「再生用 CDN ドメイン」に追加してください。",
	"이 채널은 소스에서 아직 허용하지 않은 주소에서 재생됩니다. 허용하려면 이 소스 설정의 \"재생용 CDN 도메인\"에 추가하세요.",
	"Dit kanaal speelt af vanaf een adres dat de bron nog niet toestaat. Voeg het toe aan ‘CDN-domeinen voor afspelen’ in de instellingen van deze bron om het toe te staan.",
	"Denne kanalen spilles av fra en adresse kilden ikke tillater ennå. Legg den til i «CDN-domener for avspilling» i innstillingene for denne kilden for å tillate den.",
	"Ten kanał jest odtwarzany z adresu, na który jego źródło jeszcze nie zezwala. Aby na niego zezwolić, dodaj go do „Domeny CDN do odtwarzania” w ustawieniach tego źródła.",
	"Este canal é reproduzido de um endereço que a origem ainda não permite. Para permitir, adicione-o em \"Domínios CDN para reprodução\" nas configurações desta origem.",
	"Этот канал воспроизводится с адреса, который его источник пока не разрешает. Чтобы разрешить его, добавьте его в «Домены CDN для воспроизведения» в настройках этого источника.",
	"Den här kanalen spelas upp från en adress som källan inte tillåter ännu. Lägg till den i ”CDN-domäner för uppspelning” i källans inställningar för att tillåta den.",
	"Bu kanal, kaynağının henüz izin vermediği bir adresten oynatılıyor. İzin vermek için bu kaynağın ayarlarındaki \"Oynatma için CDN alan adları\" alanına ekleyin.",
	"Цей канал відтворюється з адреси, яку його джерело ще не дозволяє. Щоб дозволити її, додайте її до «Домени CDN для відтворення» у налаштуваннях цього джерела.",
	"此频道从其来源尚未允许的地址播放。如需允许，请将其添加到此来源设置中的“播放 CDN 域名”。",
	"此頻道從其來源尚未允許的位址播放。若要允許，請將其新增至此來源設定中的「播放 CDN 網域」。",
	"Denne kanal afspilles fra en adresse, som kilden endnu ikke tillader. Tilføj den under “CDN-domæner til afspilning” i kildens indstillinger for at tillade den.",
	"Tämä kanava toistetaan osoitteesta, jota sen lähde ei vielä salli. Salli se lisäämällä se tämän lähteen asetusten kohtaan ”Toiston CDN-verkkotunnukset”.",
	"Tento kanál se přehrává z adresy, kterou jeho zdroj zatím nepovoluje. Chcete-li ji povolit, přidejte ji do „Domény CDN pro přehrávání“ v nastavení tohoto zdroje.",
}

// LiveTVPlaybackCDNDeniedMessage tells the owner where to allow a blocked
// public playback host: the source's Playback CDN domains, not the plugin's
// approved addresses. Never send it to viewers.
func LiveTVPlaybackCDNDeniedMessage(host string, languages ...string) string {
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	if host != "" {
		return host + " — " + liveTVPlaybackCDNDeniedText[locale]
	}
	return liveTVPlaybackCDNDeniedText[locale]
}

// In playbackErrorLocaleMatcher order.
var recordingHoldsText = [...]struct{ line, encoder, stream, then string }{
	{"A recording is using the last connection.", "A recording is using the last free place for converting video.", "A recording counts towards your stream limit, which is reached.", "You can watch this channel when the recording ends or is stopped."},
	{"Eine Aufnahme nutzt die letzte Verbindung.", "Eine Aufnahme nutzt den letzten freien Platz zum Umwandeln von Video.", "Eine Aufnahme zählt zu deinem Limit für gleichzeitige Streams, und das ist erreicht.", "Du kannst diesen Sender ansehen, sobald die Aufnahme endet oder gestoppt wird."},
	{"Una grabación está usando la última conexión.", "Una grabación está usando la última plaza libre para convertir vídeo.", "Una grabación cuenta para tu límite de reproducciones simultáneas, que ya se ha alcanzado.", "Podrás ver este canal cuando la grabación termine o se detenga."},
	{"Un enregistrement utilise la dernière connexion.", "Un enregistrement utilise la dernière place libre pour la conversion vidéo.", "Un enregistrement compte dans votre limite de lectures simultanées, qui est atteinte.", "Vous pourrez regarder cette chaîne quand l’enregistrement sera terminé ou arrêté."},
	{"Una registrazione sta usando l’ultima connessione.", "Una registrazione sta usando l’ultimo posto libero per la conversione video.", "Una registrazione rientra nel tuo limite di riproduzioni simultanee, che è stato raggiunto.", "Potrai guardare questo canale quando la registrazione finirà o verrà interrotta."},
	{"録画が最後の接続を使用しています。", "録画が最後の空いている動画変換枠を使用しています。", "録画も同時視聴数の上限に含まれ、上限に達しています。", "録画が終了または停止すると、このチャンネルを視聴できます。"},
	{"녹화가 마지막 연결을 사용하고 있습니다.", "녹화가 마지막 남은 동영상 변환 자리를 사용하고 있습니다.", "녹화도 동시 재생 한도에 포함되며, 한도에 도달했습니다.", "녹화가 끝나거나 중지되면 이 채널을 시청할 수 있습니다."},
	{"Een opname gebruikt de laatste verbinding.", "Een opname gebruikt de laatste vrije plek voor het omzetten van video.", "Een opname telt mee voor je limiet voor gelijktijdige streams, en die is bereikt.", "Je kunt dit kanaal bekijken zodra de opname klaar is of wordt gestopt."},
	{"Et opptak bruker den siste tilkoblingen.", "Et opptak bruker den siste ledige plassen for videokonvertering.", "Et opptak teller med i grensen din for samtidige strømmer, og den er nådd.", "Du kan se denne kanalen når opptaket er ferdig eller stoppes."},
	{"Nagranie używa ostatniego połączenia.", "Nagranie zajmuje ostatnie wolne miejsce na konwersję wideo.", "Nagranie wlicza się do Twojego limitu jednoczesnych odtworzeń, który został osiągnięty.", "Obejrzysz ten kanał, gdy nagranie się zakończy lub zostanie zatrzymane."},
	{"Uma gravação está usando a última conexão.", "Uma gravação está usando a última vaga livre para converter vídeo.", "Uma gravação conta para o seu limite de reproduções simultâneas, que foi atingido.", "Você poderá assistir a este canal quando a gravação terminar ou for interrompida."},
	{"Последнее подключение занято записью.", "Запись занимает последнее свободное место для преобразования видео.", "Запись учитывается в вашем лимите одновременных просмотров, и он исчерпан.", "Этот канал можно будет смотреть, когда запись закончится или будет остановлена."},
	{"En inspelning använder den sista anslutningen.", "En inspelning använder den sista lediga platsen för videokonvertering.", "En inspelning räknas in i din gräns för samtidiga strömmar, och den är nådd.", "Du kan titta på den här kanalen när inspelningen är klar eller stoppas."},
	{"Bir kayıt son bağlantıyı kullanıyor.", "Bir kayıt, video dönüştürme için son boş yeri kullanıyor.", "Bir kayıt, eşzamanlı yayın sınırınıza dahildir ve bu sınıra ulaşıldı.", "Kayıt bittiğinde veya durdurulduğunda bu kanalı izleyebilirsiniz."},
	{"Останнє підключення зайняте записом.", "Запис займає останнє вільне місце для перетворення відео.", "Запис враховується у вашому ліміті одночасних переглядів, і його вичерпано.", "Цей канал можна буде дивитися, коли запис завершиться або його зупинять."},
	{"有一项录制正在使用最后一个连接。", "有一项录制正在使用最后一个空闲的视频转换名额。", "录制会计入您的同时播放上限，而该上限已达到。", "录制结束或停止后，您即可观看此频道。"},
	{"有一項錄製正在使用最後一個連線。", "有一項錄製正在使用最後一個空閒的影片轉換名額。", "錄製會計入您的同時播放上限，而該上限已達到。", "錄製結束或停止後，您即可觀看此頻道。"},
	{"En optagelse bruger den sidste forbindelse.", "En optagelse bruger den sidste ledige plads til videokonvertering.", "En optagelse tæller med i din grænse for samtidige streams, og den er nået.", "Du kan se denne kanal, når optagelsen er færdig eller stoppes."},
	{"Tallennus käyttää viimeistä yhteyttä.", "Tallennus käyttää viimeistä vapaata videomuunnoksen paikkaa.", "Tallennus lasketaan samanaikaisten toistojesi rajaan, ja raja on täynnä.", "Voit katsoa tätä kanavaa, kun tallennus päättyy tai pysäytetään."},
	{"Nahrávání používá poslední připojení.", "Nahrávání používá poslední volné místo pro převod videa.", "Nahrávání se počítá do vašeho limitu současných přehrávání, který je vyčerpán.", "Tento kanál budete moci sledovat, až nahrávání skončí nebo bude zastaveno."},
}

// RecordingHoldsMessage tells whoever presses that a recording has what they need; empty
// for any other refusal.
func RecordingHoldsMessage(err error, languages ...string) string {
	var recording *core.RecordingHoldsError
	if !errors.As(err, &recording) {
		return ""
	}
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	text := recordingHoldsText[locale]
	why := text.line
	switch recording.Holds {
	case core.RecordingEncoder:
		why = text.encoder
	case core.RecordingStream:
		why = text.stream
	}
	if strings.HasSuffix(why, "。") {
		return why + text.then
	}
	return why + " " + text.then
}
