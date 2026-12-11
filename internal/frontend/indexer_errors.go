package frontend

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/core"
	"golang.org/x/text/language"
)

type IndexersPausedError = core.IndexersPausedError

const IndexersPausedCode = "indexer_paused"

var playbackErrorLocaleMatcher = language.NewMatcher([]language.Tag{
	language.English, language.German, language.Spanish, language.French, language.Italian,
	language.Japanese, language.Korean, language.Dutch, language.MustParse("nb"), language.Polish,
	language.MustParse("pt-BR"), language.Russian, language.Swedish, language.Turkish,
	language.Ukrainian, language.SimplifiedChinese, language.TraditionalChinese,
	language.Danish, language.Finnish, language.Czech,
})

// genericProblemText is what a viewer sees when a source failed: the
// owner sees the cause on the Problems page under the reference. In
// playbackErrorLocaleMatcher order.
var genericProblemText = [...]struct{ message, ref string }{
	{"Couldn't play this right now. The server owner can see what went wrong.", "Ref %s"},
	{"Das kann gerade nicht abgespielt werden. Der Serverbetreiber kann sehen, was schiefgelaufen ist.", "Ref. %s"},
	{"No se puede reproducir ahora mismo. El propietario del servidor puede ver qué salió mal.", "Ref. %s"},
	{"Impossible de lire ce contenu pour le moment. Le propriétaire du serveur peut voir ce qui s’est passé.", "Réf. %s"},
	{"Impossibile riprodurre questo contenuto adesso. Il proprietario del server può vedere cosa è andato storto.", "Rif. %s"},
	{"現在これを再生できません。サーバーの管理者が原因を確認できます。", "参照 %s"},
	{"지금은 재생할 수 없습니다. 서버 소유자가 무엇이 잘못되었는지 확인할 수 있습니다.", "참조 %s"},
	{"Dit kan nu niet worden afgespeeld. De servereigenaar kan zien wat er misging.", "Ref. %s"},
	{"Dette kan ikke spilles av akkurat nå. Servereieren kan se hva som gikk galt.", "Ref. %s"},
	{"Nie można teraz tego odtworzyć. Właściciel serwera widzi, co poszło nie tak.", "Ref. %s"},
	{"Não foi possível reproduzir isto agora. O dono do servidor pode ver o que deu errado.", "Ref. %s"},
	{"Сейчас это не удаётся воспроизвести. Владелец сервера может посмотреть, что пошло не так.", "Код %s"},
	{"Det går inte att spela upp just nu. Serverägaren kan se vad som gick fel.", "Ref. %s"},
	{"Bu şu anda oynatılamıyor. Sunucu sahibi neyin yanlış gittiğini görebilir.", "Ref. %s"},
	{"Зараз це не вдається відтворити. Власник сервера може побачити, що пішло не так.", "Код %s"},
	{"暂时无法播放。服务器所有者可以查看出了什么问题。", "参考编号 %s"},
	{"目前無法播放。伺服器擁有者可以查看發生了什麼問題。", "參考編號 %s"},
	{"Det kan ikke afspilles lige nu. Serverejeren kan se, hvad der gik galt.", "Ref. %s"},
	{"Tätä ei voi toistaa juuri nyt. Palvelimen omistaja näkee, mikä meni vikaan.", "Viite %s"},
	{"Teď to nelze přehrát. Vlastník serveru vidí, co se pokazilo.", "Ref. %s"},
}

// genericProblemCodes are the source failures a viewer cannot act on. They
// keep their machine code; the text is genericProblemText.
var genericProblemCodes = map[string]bool{
	IndexersPausedCode:         true,
	"debrid_throttled":         true,
	"indexer_budget_exhausted": true,
	"releases_rejected":        true,
	"pinned_release_failed":    true,
}

// IsGenericPlaybackProblem reports whether code's viewer text is the
// generic one, which carries no detail.
func IsGenericPlaybackProblem(code string) bool { return genericProblemCodes[code] }

var problemReferencer atomic.Pointer[func(error) string]

// SetProblemReferencer installs the lookup that records a source failure
// on the owner's Problems page and returns its reference ("P-12"). The
// lookup must be quick; nil removes any. The returned func removes this
// lookup unless another has replaced it since.
func SetProblemReferencer(fn func(error) string) (remove func()) {
	if fn == nil {
		problemReferencer.Store(nil)
		return func() {}
	}
	p := &fn
	problemReferencer.Store(p)
	return func() { problemReferencer.CompareAndSwap(p, nil) }
}

// genericProblemMessage is the viewer's text for a source failure, with
// the owner's reference when the Problems page recorded it.
func genericProblemMessage(err error, locale int) string {
	t := genericProblemText[locale]
	ref := ""
	if fn := problemReferencer.Load(); fn != nil {
		ref = strings.TrimSpace((*fn)(err))
	}
	if ref == "" {
		return t.message
	}
	return t.message + " " + fmt.Sprintf(t.ref, ref)
}

type playbackProblemReasoner interface {
	PlaybackProblemReason() core.PlaybackRejectionReason
}

// PlaybackProblemDetail maps recognized rejection reasons to fixed client
// text. Plugin-supplied strings belong in diagnostics, outside this response.
func PlaybackProblemDetail(err error) string {
	var reason playbackProblemReasoner
	if errors.Is(err, core.ErrKindCandidatesRejected) && errors.As(err, &reason) {
		switch reason.PlaybackProblemReason() {
		case core.PlaybackRejectionSceneDateMismatch:
			return "No indexed release matched this scene's date."
		}
	}
	return ""
}

// PlaybackSourceProblemText adds safe structured detail for protocols whose
// error field has room for more than the single localized summary line.
func PlaybackSourceProblemText(err error, languages ...string) string {
	code, _, message := PlaybackSourceProblem(err, languages...)
	if message == "" || IsGenericPlaybackProblem(code) {
		return message
	}
	if detail := PlaybackProblemDetail(err); detail != "" {
		return message + ": " + detail
	}
	return message
}

// The order matches playbackErrorLocaleMatcher. English uses the core wording.
var usenetLimitText = [...]string{
	"",
	"Das Usenet-Streamlimit (%d) ist erreicht. Ether erlaubt einen Stream pro %d Usenet-Verbindungen. Beende einen anderen Stream oder lege in den Wiedergabeeinstellungen ein serverweites Limit fest.",
	"Se alcanzó el límite de reproducciones de Usenet (%d). Ether permite una reproducción por cada %d conexiones de Usenet. Detén otra reproducción o establece un límite para todo el servidor en los ajustes de reproducción.",
	"La limite de lectures Usenet (%d) est atteinte. Ether autorise une lecture pour %d connexions Usenet. Arrêtez une autre lecture ou définissez une limite pour le serveur dans les réglages de lecture.",
	"È stato raggiunto il limite di stream Usenet (%d). Ether consente uno stream ogni %d connessioni Usenet. Interrompi un altro stream o imposta un limite per il server nelle impostazioni di riproduzione.",
	"Usenet ストリームの上限（%d 本）に達しました。Ether では Usenet 接続 %d 本につき 1 ストリームを利用できます。別のストリームを停止するか、再生設定でサーバー全体の上限を設定してください。",
	"Usenet 스트림 한도(%d개)에 도달했습니다. Ether에서는 Usenet 연결 %d개당 스트림 1개를 사용할 수 있습니다. 다른 스트림을 중지하거나 재생 설정에서 서버 전체 한도를 설정하세요.",
	"De limiet voor Usenet-streams (%d) is bereikt. Ether staat één stream per %d Usenet-verbindingen toe. Stop een andere stream of stel een serverbrede limiet in bij de afspeelinstellingen.",
	"Grensen for Usenet-strømmer (%d) er nådd. Ether tillater én strøm per %d Usenet-tilkoblinger. Stopp en annen strøm, eller angi en grense for hele serveren i avspillingsinnstillingene.",
	"Osiągnięto limit strumieni Usenetu (%d). Ether zezwala na jeden strumień na %d połączeń z Usenetem. Zatrzymaj inny strumień lub ustaw limit dla całego serwera w ustawieniach odtwarzania.",
	"O limite de reproduções do Usenet (%d) foi atingido. O Ether permite uma reprodução a cada %d conexões do Usenet. Pare outra reprodução ou defina um limite para o servidor nas configurações de reprodução.",
	"Достигнут предел потоков Usenet (%d). Ether разрешает один поток на каждые %d подключений к Usenet. Остановите другой поток или задайте общий предел для сервера в настройках воспроизведения.",
	"Gränsen för Usenet-strömmar (%d) har nåtts. Ether tillåter en ström per %d Usenet-anslutningar. Stoppa en annan ström eller ange en gräns för hela servern i uppspelningsinställningarna.",
	"Usenet yayın sınırına (%d) ulaşıldı. Ether, her %d Usenet bağlantısı için bir yayına izin verir. Başka bir yayını durdurun veya Oynatma ayarlarında sunucu genelinde bir sınır belirleyin.",
	"Досягнуто ліміту потоків Usenet (%d). Ether дозволяє один потік на кожні %d з’єднань з Usenet. Зупиніть інший потік або встановіть ліміт для всього сервера в налаштуваннях відтворення.",
	"Usenet 播放已达到上限（%d 路）。Ether 每 %d 个 Usenet 连接允许一路播放。请停止另一路播放，或在播放设置中设置服务器范围的上限。",
	"Usenet 播放已達上限（%d 路）。Ether 每 %d 個 Usenet 連線允許一路播放。請停止另一路播放，或在播放設定中設定伺服器的整體上限。",
	"Grænsen for Usenet-streams (%d) er nået. Ether tillader én stream pr. %d Usenet-forbindelser. Stop en anden stream, eller sæt en grænse for hele serveren i afspilningsindstillingerne.",
	"Usenet-toistojen enimmäismäärä (%d) on saavutettu. Ether sallii yhden toiston jokaista %d Usenet-yhteyttä kohti. Lopeta toinen toisto tai aseta koko palvelimen raja toistoasetuksissa.",
	"Byl dosažen limit streamů z Usenetu (%d). Ether povoluje jeden stream na každých %d připojení k Usenetu. Zastavte jiný stream nebo v nastavení přehrávání zadejte limit pro celý server.",
}

// In playbackErrorLocaleMatcher order. English uses the core error wording.
var pickedVersionUncachedText = [...]string{
	"",
	"Bei deinen Download-Diensten ist diese Version noch nicht verfügbar. Wähle eine andere Version.",
	"Tus servicios de descarga no tienen una copia lista de esta versión. Elige otra versión.",
	"Tes services de téléchargement n’ont pas de copie prête de cette version. Choisis une autre version.",
	"I tuoi servizi di download non hanno una copia pronta di questa versione. Scegli un’altra versione.",
	"ダウンロードサービスに、このバージョンの再生できるコピーがありません。別のバージョンを選んでください。",
	"다운로드 서비스에 재생할 수 있는 이 버전이 없습니다. 다른 버전을 선택하세요.",
	"Je downloaddiensten hebben geen beschikbare kopie van deze versie. Kies een andere versie.",
	"Nedlastingstjenestene dine har ingen klar kopi av denne versjonen. Velg en annen versjon.",
	"Twoje usługi pobierania nie mają gotowej kopii tej wersji. Wybierz inną wersję.",
	"Seus serviços de download não têm uma cópia pronta desta versão. Escolha outra versão.",
	"В ваших сервисах загрузки нет готовой копии этой версии. Выберите другую версию.",
	"Dina nedladdningstjänster har ingen färdig kopia av den här versionen. Välj en annan version.",
	"İndirme hizmetlerinizde bu sürümün hazır bir kopyası yok. Başka bir sürüm seçin.",
	"У ваших сервісах завантаження немає готової копії цієї версії. Виберіть іншу версію.",
	"你的下载服务没有这个版本的可播放副本。请选择其他版本。",
	"你的下載服務沒有這個版本的可播放副本。請選擇其他版本。",
	"Dine downloadtjenester har ingen klar kopi af denne version. Vælg en anden version.",
	"Latauspalveluissasi ei ole valmista kopiota tästä versiosta. Valitse toinen versio.",
	"Ve vašich stahovacích službách není připravená kopie této verze. Vyberte jinou verzi.",
}

// PlaybackSourceProblem exposes only localised, credential-free diagnostics.
// What the viewer can act on (an unreleased title, a busy Usenet account, a
// version to swap) is said plainly; a source failure only the owner can fix
// reads the generic text with its Problems reference.
func PlaybackSourceProblem(err error, languages ...string) (code string, status int, message string) {
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	if errors.Is(err, core.ErrUnreleased) {
		return "title_unreleased", http.StatusConflict, unreleasedMessage(err, locale)
	}
	var pin *core.PinnedReleaseError
	if errors.As(err, &pin) {
		return "pinned_release_failed", http.StatusUnprocessableEntity, genericProblemMessage(err, locale)
	}
	var paused *core.IndexersPausedError
	if errors.As(err, &paused) {
		return IndexersPausedCode, http.StatusServiceUnavailable, genericProblemMessage(err, locale)
	}
	var throttled *core.DebridThrottleError
	var picked *core.PickedVersionError
	var limit *core.ServerStreamLimitError
	switch {
	case errors.As(err, &limit) && limit.UsenetConnectionsPerStream > 0:
		message := limit.UsenetMessage()
		if format := usenetLimitText[locale]; format != "" {
			message = fmt.Sprintf(format, limit.Limit, limit.UsenetConnectionsPerStream)
		}
		return "usenet_stream_limit", http.StatusTooManyRequests, message
	case errors.As(err, &picked):
		if picked.Uncached && pickedVersionUncachedText[locale] != "" {
			return "version_unavailable", http.StatusConflict, pickedVersionUncachedText[locale]
		}
		return "version_unavailable", http.StatusConflict, picked.Error()
	case errors.As(err, &throttled):
		return "debrid_throttled", http.StatusTooManyRequests, genericProblemMessage(err, locale)
	case errors.Is(err, core.ErrBudgetExhausted):
		return "indexer_budget_exhausted", http.StatusTooManyRequests, genericProblemMessage(err, locale)
	case errors.Is(err, core.ErrKindCandidatesRejected):
		return "releases_rejected", http.StatusUnprocessableEntity, genericProblemMessage(err, locale)
	}
	return "", 0, ""
}

// WritePlaybackSourceProblem serves the shared source diagnostic for media
// protocols with plain-text playback errors.
func WritePlaybackSourceProblem(w http.ResponseWriter, err error, languages ...string) bool {
	code, status, msg := PlaybackSourceProblem(err, languages...)
	if msg == "" {
		return false
	}
	w.Header().Set("X-Ether-Media-Error", code)
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, msg, status)
	return true
}

// WriteAppConnectionError reports admission failures before media headers are sent.
func WriteAppConnectionError(w http.ResponseWriter, r *http.Request, err error) {
	if WritePlaybackPending(w, err, r.Header.Get("Accept-Language")) || WritePlaybackSourceProblem(w, err, r.Header.Get("Accept-Language")) {
		return
	}
	var reqLang *RequiredAudioLanguageError
	if errors.As(err, &reqLang) {
		http.Error(w, reqLang.Error(), http.StatusUnprocessableEntity)
		return
	}
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	status := http.StatusServiceUnavailable
	switch {
	case errors.Is(err, ErrUnauthorized):
		status = http.StatusUnauthorized
	case errors.Is(err, ErrStreamLimit):
		status = http.StatusTooManyRequests
	}
	http.Error(w, "Playback unavailable", status)
}
