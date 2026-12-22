package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func egressResetForTest(channels ...*egressChannel) {
	egressChannels = channels
	egressRR = 0
	paceInterval = time.Millisecond // тестам fetchNNM темп не нужен
}

func TestEgressRotatesOnBan(t *testing.T) {
	// источник отдаёт 403 на первый запрос (IP-бан), 200 — на второй;
	// канал a ловит бан, канал b продолжает работать
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) == 1 {
			w.WriteHeader(403)
			return
		}
		w.WriteHeader(200)
	}))
	defer srv.Close()

	egressResetForTest(
		&egressChannel{name: "a", client: srv.Client(), cooldown: time.Minute},
		&egressChannel{name: "b", client: srv.Client(), cooldown: time.Minute},
	)

	req, _ := http.NewRequest("GET", srv.URL, nil)

	if _, err := egressDo(req); err == nil {
		t.Fatal("403 должен вернуть ошибку")
	}

	egressMu.Lock()
	banned := egressChannels[0].bannedUntil.After(time.Now())
	egressMu.Unlock()
	if !banned {
		t.Fatal("канал a должен уйти в остывание после 403")
	}

	resp, err := egressDo(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("второй канал должен работать: %v", err)
	}
	resp.Body.Close()
}

func TestEgress429And5xxDoNotBanChannel(t *testing.T) {
	// 429/5xx — лимит или состояние самого трекера, одинаковые для всех IP:
	// канал не остывает, ответ возвращается вызывающему
	for _, code := range []int{429, 503} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))

		egressResetForTest(&egressChannel{name: "only", client: srv.Client(), cooldown: time.Minute})

		req, _ := http.NewRequest("GET", srv.URL, nil)
		resp, err := egressDo(req)
		if err != nil {
			t.Fatalf("%d возвращается без ошибки ротора: %v", code, err)
		}
		resp.Body.Close()
		srv.Close()

		egressMu.Lock()
		banned := egressChannels[0].bannedUntil.After(time.Now())
		egressMu.Unlock()
		if banned {
			t.Fatalf("%d не должен банить канал", code)
		}
	}
}

func TestEgressCooldownGrowsAndRecovers(t *testing.T) {
	c := &egressChannel{name: "x", cooldown: 5 * time.Minute}
	egressResetForTest(c)

	c.ban("первый")
	if c.cooldown != 15*time.Minute {
		t.Fatalf("кулдаун 5м → 15м, получили %s", c.cooldown)
	}
	c.ban("второй")
	if c.cooldown != 45*time.Minute {
		t.Fatalf("кулдаун 15м → 45м, получили %s", c.cooldown)
	}
	c.ban("третий")
	c.ban("четвёртый")
	if c.cooldown != 2*time.Hour {
		t.Fatalf("потолок 2ч, получили %s", c.cooldown)
	}

	// канал ответил 200 через fallback («все остыли → самый старый») — бан
	// снят, кулдаун снова базовый: следующий бан снова 5 минут
	c.recover()
	if !c.bannedUntil.IsZero() || c.cooldown != 5*time.Minute {
		t.Fatalf("после успеха канал чист: bannedUntil=%v cooldown=%s", c.bannedUntil, c.cooldown)
	}
}

func TestEgressSuccessfulChannelRecovers(t *testing.T) {
	// единственный канал забанен (fallback всё равно берёт его), источник
	// отвечает 200 — после egressDo бан снят
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer srv.Close()

	c := &egressChannel{name: "only", client: srv.Client(), cooldown: 5 * time.Minute}
	egressResetForTest(c)
	c.ban("до этого")

	req, _ := http.NewRequest("GET", srv.URL, nil)
	resp, err := egressDo(req)
	if err != nil {
		t.Fatalf("fallback-канал должен ответить: %v", err)
	}
	resp.Body.Close()

	if !c.bannedUntil.IsZero() {
		t.Fatal("успешный запрос должен снять бан с канала")
	}
}

func TestEgressInitParsesSpec(t *testing.T) {
	t.Setenv("ROTOR_PROXY", "direct, ae=socks5://172.17.0.1:3131, bad, es=::noparse")
	egressResetForTest()
	egressInit()

	if len(egressChannels) != 2 {
		t.Fatalf("2 канала (битые пропущены), получили %d", len(egressChannels))
	}
	if egressChannels[0].name != "direct" || egressChannels[1].name != "ae" {
		t.Fatalf("имена каналов: %s, %s", egressChannels[0].name, egressChannels[1].name)
	}
	if egressChannels[1].client.Transport == nil {
		t.Fatal("у прокси-канала должен быть транспорт с прокси")
	}
	if egressRetries() != 2 {
		t.Fatalf("2 канала → минимум 2 повтора, получили %d", egressRetries())
	}

	t.Setenv("ROTOR_PROXY", "direct,a=socks5://127.0.0.1:1,b=socks5://127.0.0.1:2,c=socks5://127.0.0.1:3")
	egressResetForTest()
	egressInit()
	if n := len(egressChannels); n != 4 {
		t.Fatalf("4 канала, получили %d", n)
	}
	if egressRetries() != 3 {
		t.Fatalf("4 канала → 3 повтора (обойти все), получили %d", egressRetries())
	}
}

func TestEgressInitNoEnvIsDirectOnly(t *testing.T) {
	t.Setenv("ROTOR_PROXY", "")
	egressResetForTest()
	egressInit()

	if len(egressChannels) != 1 || egressChannels[0].name != "direct" {
		t.Fatalf("без env — один прямой канал, получили %v", egressNames())
	}
}

// rtFunc — RoundTripper из функции: канал-заглушка без сети
type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFetchNNMRotatesToWorkingChannel(t *testing.T) {
	// канал a отдаёт 403 (Cloudflare), канал b — страницу: fetchNNM без
	// паузы уходит на b и возвращает тело, a остывает
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("привет"))
	}))
	defer srv.Close()

	challenged := &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 403, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	})}

	egressResetForTest(
		&egressChannel{name: "a", client: challenged, cooldown: time.Minute},
		&egressChannel{name: "b", client: srv.Client(), cooldown: time.Minute},
	)

	got, err := fetchNNM(srv.URL, "")
	if err != nil {
		t.Fatalf("рабочий канал должен ответить: %v", err)
	}
	if got != "привет" {
		t.Fatalf("тело страницы, получили %q", got)
	}

	egressMu.Lock()
	aBanned := egressChannels[0].bannedUntil.After(time.Now())
	egressMu.Unlock()
	if !aBanned {
		t.Fatal("канал a должен остывать после 403")
	}
}

func TestFetchNNMExhaustedKeepsURLInError(t *testing.T) {
	// все каналы сели — ошибка прежнего вида «<url>: HTTP 403 (…)»: её
	// текст сервис показывает в UI и шлёт расширению
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
	}))
	defer srv.Close()

	egressResetForTest(
		&egressChannel{name: "a", client: srv.Client(), cooldown: time.Minute},
		&egressChannel{name: "b", client: srv.Client(), cooldown: time.Minute},
	)

	_, err := fetchNNM(srv.URL, "")
	if err == nil {
		t.Fatal("все каналы сели — ошибка")
	}
	if !strings.Contains(err.Error(), srv.URL+": HTTP 403") {
		t.Fatalf("в ошибке должен быть URL: %v", err)
	}
}

func TestPaceLimitsBurst(t *testing.T) {
	// ведро на 2 + один токен в интервал: пять слотов занимают не меньше
	// трёх интервалов — стартовый шквал в 88 запросов за секунду невозможен
	paceInterval = 40 * time.Millisecond
	t.Cleanup(func() { paceInterval = time.Millisecond })

	deadline := time.Now().Add(2 * time.Second)
	for len(paceTokens) < cap(paceTokens) && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if len(paceTokens) < 2 {
		t.Fatal("ведро не наполнилось до старта замера")
	}

	start := time.Now()
	for i := 0; i < 5; i++ {
		pace()
	}
	if d := time.Since(start); d < 3*paceInterval {
		t.Fatalf("5 слотов заняли %s, минимум 3 интервала (%s)", d, 3*paceInterval)
	}
}
