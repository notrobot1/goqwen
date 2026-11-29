# goqwen

Локальный запуск моделей **Qwen** (Qwen2.5, Qwen2.5-Coder, Qwen3, Qwen3-Embedding) на чистом Go.

- Только стандартная библиотека: без cgo, без llama.cpp, без сторонних модулей.
- Читает официальные файлы GGUF (в том числе разбитые на части).
- Векторные вычисления вынесены в пакет `vec/` и выбирают реализацию под процессор.
- Диалог с историей, потоковый вывод, инструменты (tools), режим рассуждений Qwen3, векторизация текста (Qwen3-Embedding).
- Встроенный каталог моделей и загрузчик с Hugging Face с докачкой.

Требуется Go 1.21+. Имя модуля — `goqwen`; при публикации замените его в `go.mod` и импортах на свой путь.

## Быстрый старт

```go
ctx := context.Background()

// Скачать модель из каталога (если её ещё нет) и загрузить.
path, err := goqwen.Models.Download(ctx, goqwen.Qwen25_05B, goqwen.Q8_0, nil)
model, err := goqwen.Load(path, nil) // или goqwen.Load("/path/model.gguf", nil)

chat := model.NewChat(&goqwen.ChatOptions{System: "Отвечай кратко."})

resp, err := chat.Send(ctx, "Привет! Кто ты?")
fmt.Println(resp.Content)

// Потоковый вывод; диалог помнит предыдущие реплики.
resp, err = chat.SendStream(ctx, "Расскажи подробнее", func(text string) { fmt.Print(text) })
```

Один вопрос без истории: `answer, err := model.Ask(ctx, "…")`.
Продолжение произвольного текста без шаблона диалога: `model.Complete(ctx, prompt, nil, nil)`.

## Каталог моделей

`goqwen.Models` — структура `Catalog` со списком моделей, которые можно загрузить:

```go
for _, m := range goqwen.Models.Models {
    fmt.Println(m.ID, m.Family, m.Parameters, m.Quants())
}
m, ok := goqwen.Models.Find("qwen2.5-7b-instruct")
small := goqwen.Models.FitsIn(4 << 30)        // модели, у которых есть вариант до 4 ГБ
path, err := goqwen.Models.Download(ctx, goqwen.Qwen3_4B, goqwen.Q4KM, &goqwen.DownloadOptions{
    Dir:      "./models",
    Progress: func(p goqwen.DownloadProgress) { /* p.Done / p.Total */ },
})
```

| Семейство | Модели | Константы |
|---|---|---|
| Qwen2.5 | 0.5B, 1.5B, 3B, 7B, 14B, 32B, 72B | `Qwen25_05B` … `Qwen25_72B` |
| Qwen2.5-Coder | 0.5B, 1.5B, 3B, 7B, 14B, 32B | `Qwen25Coder_05B` … `Qwen25Coder_32B` |
| Qwen3 | 0.6B, 1.7B, 4B, 8B, 14B, 32B | `Qwen3_06B` … `Qwen3_32B` |
| Qwen3-Embedding | 0.6B, 4B, 8B | `Qwen3Embd_06B`, `Qwen3Embd_4B`, `Qwen3Embd_8B` |

Квантования: `Q2K`, `Q3KM`, `Q4_0`, `Q4KM`, `Q5_0`, `Q5KM`, `Q6K`, `Q8_0`, `FP16` (набор зависит от модели).
Каталог можно дополнять своими записями — это обычный срез. Любой другой GGUF архитектуры `qwen2`/`qwen3` загружается через `Load` по пути.

Модели скачиваются в `<кэш пользователя>/goqwen` (переопределяется `DownloadOptions.Dir` или переменной `GOQWEN_MODELS`). Зеркало Hugging Face задаётся `HF_ENDPOINT`, токен — `HF_TOKEN`.

## Инструменты (tools)

Инструмент с обработчиком библиотека вызывает сама и возвращает результат модели:

```go
weather := goqwen.Tool{
    Name:        "get_weather",
    Description: "Get the current weather in a given city",
    Parameters: goqwen.ObjectSchema(map[string]map[string]any{
        "city": goqwen.PropString("City name"),
    }, "city"),
    Handler: goqwen.ToolFunc(func(ctx context.Context, a struct {
        City string `json:"city"`
    }) (string, error) {
        return `{"temperature_c": 7, "condition": "rain"}`, nil
    }),
}
chat := model.NewChat(&goqwen.ChatOptions{Tools: []goqwen.Tool{weather}})
resp, _ := chat.Send(ctx, "What's the weather in Kyiv?")
fmt.Println(resp.Content, len(resp.Executed))
```

Инструмент без `Handler` возвращается вызывающей стороне:

```go
resp, _ := chat.Send(ctx, "…")
for _, call := range resp.ToolCalls {        // resp.FinishReason == "tool_calls"
    var args struct{ A, B float64 }
    call.Bind(&args)
    chat.AddToolResult(call.Name, fmt.Sprint(args.A*args.B))
}
resp, _ = chat.Continue(ctx, nil)
```

Список инструментов можно менять на ходу: `chat.SetTools(...)`, `chat.AddTool(...)`.
Маленькие модели (0.5B) вызывают инструменты неуверенно — для этого лучше брать 1.5B и больше.

## Векторизация текста (Embedding)

`model.Embed` возвращает L2-нормированный вектор для произвольного текста. Метод рассчитан на модели **Qwen3-Embedding**; он использует скрытое состояние последнего токена после всех слоёв трансформера (EOS pooling).

```go
ctx := context.Background()

path, _ := goqwen.Models.Download(ctx, goqwen.Qwen3Embd_4B, goqwen.Q4KM, nil)
model, _ := goqwen.Load(path, nil)
defer model.Close()

// Эмбеддинг документа — чистый текст.
docVec, _ := model.Embed(ctx, "Go — компилируемый статически типизированный язык.")

// Эмбеддинг поискового запроса.
// Qwen3-Embedding ожидает инструкцию перед запросом; без неё качество поиска ниже.
queryVec, _ := model.Embed(ctx, "Instruct: Retrieve relevant passages\nQuery: язык программирования Go")

// Оба вектора L2-нормированы → косинусное сходство = скалярное произведение.
score := dot(queryVec, docVec)
fmt.Printf("сходство: %.4f\n", score)
```

```go
func dot(a, b []float32) float32 {
    var s float32
    for i := range a {
        s += a[i] * b[i]
    }
    return s
}
```

### Формат инструкции

Qwen3-Embedding обучена с инструкциями для запросов. Документы индексируются без инструкции:

| Тип | Формат |
|---|---|
| Поисковый запрос | `"Instruct: <задача>\nQuery: <текст>"` |
| Документ / пассаж | `"<текст>"` |
| Семантическое сходство | без инструкции для обеих сторон |

Текст обрезается окном контекста модели (по умолчанию 4096 токенов); для длинных документов увеличьте `Options.ContextSize`.

### Выбор модели

| Модель | Размер Q4KM | Размерность вектора | Когда брать |
|---|---|---|---|
| `Qwen3Embd_06B` | ~0.4 ГБ | 1024 | быстрое прототипирование |
| `Qwen3Embd_4B` | ~2.5 ГБ | 2560 | баланс скорости и качества |
| `Qwen3Embd_8B` | ~5.0 ГБ | 4096 | максимальное качество |

Размерность вектора можно узнать из `model.Info().Dim` после загрузки.

### Пример: семантический поиск и RAG

Полный пример — индексирование корпуса, поиск ближайших соседей, генерация ответа по найденным фрагментам.

```go
package main

import (
	"context"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"

	"goqwen"
)

// --- Типы ---

type Doc struct {
	Text string
	Vec  []float32
}

type SearchResult struct {
	Doc   Doc
	Score float32
}

// --- Индексирование ---

// embedDocs возвращает срез Doc с заполненными векторами.
// Документы передаются как есть — без инструкции.
func embedDocs(ctx context.Context, emb *goqwen.Model, texts []string) ([]Doc, error) {
	docs := make([]Doc, len(texts))
	for i, t := range texts {
		v, err := emb.Embed(ctx, t)
		if err != nil {
			return nil, fmt.Errorf("doc[%d]: %w", i, err)
		}
		docs[i] = Doc{Text: t, Vec: v}
	}
	return docs, nil
}

// --- Поиск ---

// search возвращает k ближайших документов для запроса.
// Запрос оборачивается инструкцией, рекомендованной Qwen3-Embedding.
func search(ctx context.Context, emb *goqwen.Model, docs []Doc, query string, k int) ([]SearchResult, error) {
	qVec, err := emb.Embed(ctx, "Instruct: Retrieve relevant passages to answer the question\nQuery: "+query)
	if err != nil {
		return nil, err
	}

	results := make([]SearchResult, len(docs))
	for i, d := range docs {
		results[i] = SearchResult{Doc: d, Score: dot(qVec, d.Vec)}
	}
	sort.Slice(results, func(i, j int) bool { return results[i].Score > results[j].Score })

	if k > len(results) {
		k = len(results)
	}
	return results[:k], nil
}

// --- RAG ---

// ask находит релевантные фрагменты и отвечает на вопрос с их помощью.
func ask(ctx context.Context, emb, chat *goqwen.Model, docs []Doc, question string) (string, error) {
	hits, err := search(ctx, emb, docs, question, 3)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	sb.WriteString("Используй только эти фрагменты:\n\n")
	for i, h := range hits {
		fmt.Fprintf(&sb, "[%d] %s\n\n", i+1, h.Doc.Text)
	}
	sb.WriteString("Вопрос: ")
	sb.WriteString(question)

	c := chat.NewChat(&goqwen.ChatOptions{
		System: "Отвечай точно и кратко, опираясь только на предоставленные фрагменты.",
	})
	resp, err := c.Send(ctx, sb.String())
	if err != nil {
		return "", err
	}
	return resp.Content, nil
}

// --- Вспомогательные функции ---

func dot(a, b []float32) float32 {
	var s float32
	for i := range a {
		s += a[i] * b[i]
	}
	return s
}

func l2(v []float32) float64 {
	var s float64
	for _, x := range v {
		s += float64(x) * float64(x)
	}
	return math.Sqrt(s)
}

// --- main ---

func main() {
	ctx := context.Background()

	// Загружаем embedding-модель.
	embPath, err := goqwen.Models.Download(ctx, goqwen.Qwen3Embd_4B, goqwen.Q4KM, nil)
	if err != nil {
		log.Fatal(err)
	}
	embModel, err := goqwen.Load(embPath, nil)
	if err != nil {
		log.Fatal(err)
	}
	defer embModel.Close()

	// Загружаем генеративную модель для ответа.
	chatPath, err := goqwen.Models.Download(ctx, goqwen.Qwen3_4B, goqwen.Q4KM, nil)
	if err != nil {
		log.Fatal(err)
	}
	chatModel, err := goqwen.Load(chatPath, nil)
	if err != nil {
		log.Fatal(err)
	}
	defer chatModel.Close()

	// Корпус документов.
	corpus := []string{
		"Go — компилируемый статически типизированный язык программирования, разработанный в Google в 2007 году.",
		"Горутины — легковесные потоки выполнения Go; планировщик мультиплексирует их по OS-потокам.",
		"Интерфейсы в Go реализуются неявно: достаточно того, что тип содержит все нужные методы.",
		"Пакет sync предоставляет примитивы синхронизации: Mutex, RWMutex, WaitGroup, Once.",
		"Go компилируется в один статический бинарник без внешних зависимостей в рантайме.",
		"Каналы — основной способ передачи данных между горутинами; select позволяет ждать сразу несколько каналов.",
		"Дженерики появились в Go 1.18 и позволяют писать типобезопасный код с параметрами типов.",
		"Инструмент go test встроен в язык и поддерживает юнит-тесты, бенчмарки и фаззинг.",
	}

	// Индексируем корпус.
	fmt.Println("индексирование...")
	docs, err := embedDocs(ctx, embModel, corpus)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("проиндексировано %d документов, размерность вектора: %d\n\n",
		len(docs), embModel.Info().Dim)

	// Семантический поиск.
	question := "как общаются горутины?"
	hits, err := search(ctx, embModel, docs, question, 3)
	if err != nil {
		log.Fatal(err)
	}

	fmt.Printf("запрос: %q\n", question)
	fmt.Println("топ-3 результата:")
	for i, h := range hits {
		fmt.Printf("  %d. [%.4f] %s\n", i+1, h.Score, h.Doc.Text)
	}
	fmt.Println()

	// RAG: генерация ответа по найденным фрагментам.
	fmt.Printf("генерация ответа...\n")
	answer, err := ask(ctx, embModel, chatModel, docs, question)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("ответ:", answer)

	// Пример: сравнение семантической близости двух предложений.
	fmt.Println()
	pairs := [][2]string{
		{"горутины в Go", "легковесные потоки"},
		{"горутины в Go", "синтаксис Python"},
		{"интерфейсы Go", "duck typing"},
	}
	fmt.Println("семантическое сходство пар:")
	for _, p := range pairs {
		a, _ := embModel.Embed(ctx, p[0])
		b, _ := embModel.Embed(ctx, p[1])
		fmt.Printf("  %.4f  %q  ↔  %q\n", dot(a, b), p[0], p[1])
	}
}
```

**Вывод программы** (пример):

```
индексирование...
проиндексировано 8 документов, размерность вектора: 2560

запрос: "как общаются горутины?"
топ-3 результата:
  1. [0.8241] Каналы — основной способ передачи данных между горутинами; select позволяет ждать сразу несколько каналов.
  2. [0.7318] Горутины — легковесные потоки выполнения Go; планировщик мультиплексирует их по OS-потокам.
  3. [0.6102] Пакет sync предоставляет примитивы синхронизации: Mutex, RWMutex, WaitGroup, Once.

генерация ответа...
ответ: Горутины общаются через каналы. Оператор select позволяет ждать данных сразу из нескольких каналов одновременно.

семантическое сходство пар:
  0.8714  "горутины в Go"  ↔  "легковесные потоки"
  0.3201  "горутины в Go"  ↔  "синтаксис Python"
  0.7956  "интерфейсы Go"  ↔  "duck typing"
```

> **Масштабирование.** Для продакшн-корпусов сохраняйте эмбеддинги на диск (например, `encoding/gob` или `encoding/json`) и используйте приближённый поиск ближайших соседей (HNSW, IVF). Пример выше делает линейный перебор — он подходит для тысяч документов, но медленно работает на миллионах.

## Настройки

```go
model, _ := goqwen.Load(path, &goqwen.Options{
    Threads:       8,     // 0 — по числу ядер
    ContextSize:   8192,  // 0 — 4096
    ExpandWeights: false, // true — распаковать веса в float32 (быстрее, больше памяти)
})

s := goqwen.DefaultSampling() // temperature 0.7, top-k 20, top-p 0.8, штраф за повторы 1.05
s.MaxTokens = 512
chat := model.NewChat(&goqwen.ChatOptions{
    Sampling: &s,          // goqwen.Greedy() — детерминированный ответ
    Thinking: true,        // режим рассуждений Qwen3 → resp.Reasoning
})
```

`Response` содержит `Content`, `Reasoning`, `ToolCalls`, `Executed`, `FinishReason` (`stop` / `length` / `tool_calls`), `Usage` и `Elapsed`.
Когда история перестаёт помещаться в окно контекста, самые старые реплики отбрасываются.
`Model` потокобезопасна: из одной модели можно создавать много независимых `Chat`.

## Пакет `vec`: оптимизация под железо

Вся арифметика (скалярное произведение, axpy, умножение квантованной строки на вектор, RMSNorm, softmax, RoPE, распаковка квантованных форматов) лежит в `vec/`. Реализация выбирается при старте:

| Платформа | Реализация | Как выбирается |
|---|---|---|
| amd64 | AVX-512F | CPUID + XGETBV во время выполнения |
| amd64 | AVX2 + FMA + F16C | CPUID + XGETBV во время выполнения |
| arm64 | NEON | всегда (обязательная часть ARMv8) |
| остальные | чистый Go | — |

Ассемблер — штатный ассемблер Go (файлы `kernels_*.s`), определение возможностей процессора написано в самом пакете.
`vec.Level()` показывает активный набор, `vec.SetLevel("generic")` переключает его принудительно (для отладки и замеров).

Замеры на одном ядре Xeon (скалярное произведение 4096 элементов): чистый Go — 1136 нс, AVX2 — 135 нс, AVX-512 — 89 нс.

## Скорость и память

- Память ≈ размер файла модели + KV-кэш (растёт вместе с диалогом).
- Самый быстрый формат на x86 — **Q8_0**: для него есть прямое SIMD-ядро. Qwen2.5-0.5B Q8_0 даёт около 14 токенов/с на одном ядре; вычисления распараллелены по потокам.
- Остальные квантованные форматы (Q4_K_M и т.д.) распаковываются построчно обычным Go-кодом и работают в несколько раз медленнее. `Options.ExpandWeights` распаковывает веса один раз при загрузке: скорость близка к Q8_0, но памяти нужно 4 байта на параметр.
- На arm64 прямого ядра для Q8_0 нет: строка распаковывается, затем перемножается через NEON.

## Что проверено

- Логиты совпадают с llama.cpp (Qwen2.5 и Qwen3; на модели fp16 расхождение ≤ 0.023 при диапазоне ~30), одинаково на AVX-512, AVX2 и чистом Go.
- Токенизатор совпал с эталонным токенизатором Hugging Face на 437 строках (кириллица, CJK, эмодзи, код, пробелы).
- Распаковка всех форматов квантования побитно совпала с эталонной реализацией из пакета `gguf`.
- `go test ./...`; сквозной тест на модели: `GOQWEN_TEST_MODEL=/path/model.gguf go test -run Model`.

## Ограничения

- NEON-ядра для arm64 собираются и проходят `go vet`, но на реальном ARM-процессоре не запускались.
- Нет NFC-нормализации Unicode в токенизаторе (в стандартной библиотеке её нет); на обычном тексте это не влияет.
- Не поддерживаются MoE-модели (Qwen3-30B-A3B и т.п.), мультимодальные (VL) и форматы квантования IQ*.
- Промпт вычисляется по одному токену, без пакетной обработки и без GPU.

## Консольная утилита

```
go run ./cmd/qwen -list
go run ./cmd/qwen -model qwen2.5-1.5b-instruct -quant q8_0
go run ./cmd/qwen -file ./model.gguf -p "Привет" -temp 0
```

## Структура

```
qwen.go, chat.go, tools.go, template.go, sampler.go   публичный API
catalog.go, catalog_data.go, download.go               каталог моделей и загрузка
vec/                                                   векторные вычисления + SIMD
internal/gguf, internal/tokenizer, internal/nn         формат файла, BPE, трансформер
cmd/qwen, examples/                                    утилита и примеры
```
