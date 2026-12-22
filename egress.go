package main

// egress — ротор исходящих каналов к трекеру: прямые запросы и SOCKS5-туннели
// через свои VPS (SSH -D на docker-gateway хоста). NNM за Cloudflare
// челленджит датацентровые IP точечно и надолго (nl — с 13.12.2026): канал,
// словивший 403 или сетевой сбой, уходит в остывание, запрос идёт через
// следующий живой. Формат каналов — как у tracker-top, env ROTOR_PROXY:
//
//	direct,ae=socks5://172.17.0.1:3131,ae2=socks5://172.17.0.1:3132
//
// От tracker-top отличается одним: канал, ответивший 200, сразу выходит из
// остывания и сбрасывает выросший кулдаун — «отпустило» подхватывается с
// первого же удачного запроса, а не через «все остыли → берем самый старый».

import (
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	egressBaseCooldown = 5 * time.Minute // первый бан; растёт ×3 до потолка
	egressMaxCooldown  = 2 * time.Hour
	egressTimeout      = 20 * time.Second // как у прежнего прямого клиента
)

type egressChannel struct {
	name        string
	client      *http.Client
	bannedUntil time.Time
	cooldown    time.Duration // растёт с каждым баном подряд
}

var (
	egressMu       sync.Mutex
	egressChannels []*egressChannel
	egressRR       int
)

// egressInit — каналы из env ROTOR_PROXY: «direct» и именованные прокси
// (socks5:// или http://). Без env — один прямой канал, как раньше.
func egressInit() {
	spec := os.Getenv("ROTOR_PROXY")
	if spec == "" {
		spec = "direct"
	}

	egressChannels = nil
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		name, addr := "direct", part
		if i := strings.IndexByte(part, '='); i > 0 {
			name, addr = part[:i], part[i+1:]
		}

		tr := &http.Transport{
			MaxIdleConns:        8,
			IdleConnTimeout:     60 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
		}

		if addr != "direct" {
			u, err := url.Parse(addr)
			if err != nil || u.Host == "" {
				log.Printf("egress: канал %s пропущен — не разобрать %q", name, addr)
				continue
			}
			tr.Proxy = http.ProxyURL(u)
		}

		egressChannels = append(egressChannels, &egressChannel{
			name:     name,
			client:   &http.Client{Timeout: egressTimeout, Transport: tr},
			cooldown: egressBaseCooldown,
		})
	}

	if len(egressChannels) == 0 {
		egressChannels = []*egressChannel{{
			name:     "direct",
			client:   &http.Client{Timeout: egressTimeout},
			cooldown: egressBaseCooldown,
		}}
	}

	log.Printf("egress: каналов %d: %s", len(egressChannels), egressNames())
}

func egressNames() string {
	var b strings.Builder
	for i, c := range egressChannels {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(c.name)
	}
	return b.String()
}

// egressRetries — сколько раз запрос может сменить канал: по одному на каждый
// канал сверх первого (минимум 2 — прежние три попытки)
func egressRetries() int {
	egressMu.Lock()
	defer egressMu.Unlock()

	if n := len(egressChannels) - 1; n > 2 {
		return n
	}
	return 2
}

// ban — канал в остывание; кулдаун растёт с каждым баном подряд
// (5м → 15м → 45м, потолок 2ч)
func (c *egressChannel) ban(reason string) {
	egressMu.Lock()
	defer egressMu.Unlock()

	c.bannedUntil = time.Now().Add(c.cooldown)
	c.cooldown *= 3
	if c.cooldown > egressMaxCooldown {
		c.cooldown = egressMaxCooldown
	}

	log.Printf("egress: канал %s остывает %s (%s)", c.name, time.Until(c.bannedUntil).Round(time.Second), reason)
}

// recover — канал ответил: бан снят, кулдаун снова базовый
func (c *egressChannel) recover() {
	egressMu.Lock()
	defer egressMu.Unlock()

	if c.bannedUntil.IsZero() && c.cooldown == egressBaseCooldown {
		return
	}

	wasBanned := time.Now().Before(c.bannedUntil)
	c.bannedUntil = time.Time{}
	c.cooldown = egressBaseCooldown

	if wasBanned {
		log.Printf("egress: канал %s снова в строю", c.name)
	}
}

// egressPick — следующий живой канал (round-robin); все остыли — самый
// давно остывший (лучше попытка, чем отказ)
func egressPick() *egressChannel {
	egressMu.Lock()
	defer egressMu.Unlock()

	now := time.Now()

	var oldest *egressChannel
	for i := 0; i < len(egressChannels); i++ {
		c := egressChannels[(egressRR+i)%len(egressChannels)]
		if now.After(c.bannedUntil) {
			egressRR = (egressRR + i + 1) % len(egressChannels)
			return c
		}
		if oldest == nil || c.bannedUntil.Before(oldest.bannedUntil) {
			oldest = c
		}
	}

	return oldest
}

// egressDo — запрос через ротор. Канал остывает при 403 (Cloudflare
// челленджит IP — следующий запрос выйдет с другого) и сетевых сбоях
// (туннель лёг). 429 и 5xx канал НЕ банят: это лимит/состояние самого
// трекера, одинаковый для всех IP — ответ возвращается вызывающему.
func egressDo(req *http.Request) (*http.Response, error) {
	ch := egressPick()

	resp, err := ch.client.Do(req)
	if err != nil {
		ch.ban(err.Error())
		return nil, fmt.Errorf("канал %s: %w", ch.name, err)
	}

	if resp.StatusCode == 403 {
		resp.Body.Close()
		ch.ban(fmt.Sprintf("HTTP 403 от %s", req.Host))
		return nil, fmt.Errorf("HTTP 403 (канал %s)", ch.name)
	}

	ch.recover()
	return resp, nil
}

// ----- темп запросов к трекеру
//
// После рестарта первый опрос ленты запускал добор постеров для всех разовых
// раздач сразу — 88 поисков за секунду (22.12.2026); NNM держит ~75 и дальше
// отвечает 503 на серию (99 × 503 за 5 с), роняя и клик пользователя по кнопке,
// и такой всплеск с туннелей — путь к челленджу IP, как у nl. Ведро на
// paceBurst запросов, далее один в paceInterval: клик ждёт слот ≤ 400 мс,
// фон в 88 поисков растягивается на полминуты.

var (
	paceInterval = 400 * time.Millisecond
	paceTokens   = make(chan struct{}, 2)
)

func init() {
	paceTokens <- struct{}{}
	paceTokens <- struct{}{}

	go func() {
		for {
			time.Sleep(paceInterval)
			select {
			case paceTokens <- struct{}{}:
			default:
			}
		}
	}()
}

// pace — занять слот перед запросом к трекеру
func pace() {
	<-paceTokens
}

// egressStatus — живые/остывающие каналы для /healthz
func egressStatus() []map[string]any {
	egressMu.Lock()
	defer egressMu.Unlock()

	out := make([]map[string]any, 0, len(egressChannels))
	for _, c := range egressChannels {
		left := 0
		if d := time.Until(c.bannedUntil); d > 0 {
			left = int(d.Seconds())
		}
		out = append(out, map[string]any{
			"name":    c.name,
			"banned":  left > 0,
			"unban_s": left,
		})
	}
	return out
}
