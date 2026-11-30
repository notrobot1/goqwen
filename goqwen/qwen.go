// Package goqwen запускает языковые модели Qwen (Qwen2.5, Qwen2.5-Coder,
// Qwen3) локально, на чистом Go: без cgo, без llama.cpp и без каких-либо
// сторонних зависимостей — только стандартная библиотека.
//
// Модели читаются из официальных файлов GGUF. Вся арифметика вынесена в
// пакет goqwen/vec, который сам выбирает реализацию под процессор
// (AVX-512, AVX2+FMA, NEON или переносимый Go).
//
// Минимальный пример:
//
//	path, _ := goqwen.Models.Download(ctx, goqwen.Qwen25_05B, goqwen.Q8_0, nil)
//	model, _ := goqwen.Load(path, nil)
//	chat := model.NewChat(nil)
//	resp, _ := chat.Send(ctx, "Привет! Кто ты?")
//	fmt.Println(resp.Content)
package goqwen

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"

	"github.com/notrobot1/goqwen/goqwen/internal/gguf"
	"github.com/notrobot1/goqwen/goqwen/internal/llamacpp"
	"github.com/notrobot1/goqwen/goqwen/internal/nn"
	"github.com/notrobot1/goqwen/goqwen/internal/tokenizer"
	"github.com/notrobot1/goqwen/goqwen/vec"
)

// Options — параметры загрузки модели. Нулевое значение (или nil) годится.
type Options struct {
	// Threads — число потоков вычислений. 0 — по числу ядер.
	Threads int
	// ContextSize — размер окна контекста в токенах. 0 — 4096 (но не больше,
	// чем поддерживает модель). Память под контекст выделяется по мере роста
	// диалога, а не сразу.
	ContextSize int
	// ExpandWeights распаковывает квантованные веса в float32 при загрузке:
	// генерация заметно быстрее для форматов без прямого SIMD-ядра (все,
	// кроме Q8_0 на x86), но памяти нужно в 4–8 раз больше размера файла.
	ExpandWeights bool
	// Progress вызывается при загрузке весов (может быть nil).
	Progress func(done, total int)
	// Verbose включает внутренние логи llama.cpp (Metal компиляция шейдеров,
	// распределение слоёв по GPU и т.д.). По умолчанию выключено.
	Verbose bool
}

// Info — сведения о загруженной модели.
type Info struct {
	Name         string // имя из метаданных файла
	Architecture string // "qwen2" (Qwen2/2.5) или "qwen3"
	Layers       int
	Dim          int
	Heads        int
	Vocab        int
	ContextSize  int    // действующее окно контекста
	TrainContext int    // максимальный контекст модели
	WeightFormat string // формат основных матриц: "Q8_0", "Q4_K", "F32", ...
	WeightBytes  int64  // память под веса
	Threads      int
	SIMD         string // набор инструкций пакета vec: "avx512", "avx2", "neon", "generic"
}

// Model — загруженная модель. Потокобезопасна: из одной модели можно
// создавать сколько угодно независимых диалогов (Chat).
type Model struct {
	net  *nn.Model
	llm  *llamacpp.Model // llama.cpp backend (nil = чистый Go)
	tok  *tokenizer.Tokenizer
	ctx  int
	stop map[int]bool // токены конца ответа

	thinkOpen, thinkClose, toolOpen, toolClose int // -1, если таких токенов нет
}

// Load загружает модель из файла GGUF. Для модели, разбитой на части
// (…-00001-of-0000N.gguf), достаточно указать любую часть — остальные
// должны лежать рядом.
func Load(path string, opts *Options) (*Model, error) {
	var o Options
	if opts != nil {
		o = *opts
	}
	if o.Threads <= 0 {
		o.Threads = runtime.NumCPU()
	}

	f, err := gguf.Open(path)
	if err != nil {
		return nil, fmt.Errorf("goqwen: %w", err)
	}
	defer f.Close()

	tokens, _ := f.Meta["tokenizer.ggml.tokens"].([]string)
	types, _ := f.Meta["tokenizer.ggml.token_type"].([]int32)
	merges, _ := f.Meta["tokenizer.ggml.merges"].([]string)
	if len(tokens) == 0 || len(merges) == 0 {
		return nil, errors.New("goqwen: в файле нет словаря токенизатора (нужен BPE-словарь tokenizer.ggml.*)")
	}

	net, err := nn.Load(f, o.Threads, o.ExpandWeights, o.Progress)
	if err != nil {
		return nil, fmt.Errorf("goqwen: %w", err)
	}
	if net.Vocab != len(tokens) {
		return nil, errors.New("goqwen: размер словаря не совпадает с размером матрицы эмбеддингов")
	}

	// Вычисляем размер контекста до создания модели.
	ctxSize := o.ContextSize
	if ctxSize <= 0 {
		ctxSize = 4096
	}
	if ctxSize > net.CtxTrain {
		ctxSize = net.CtxTrain
	}

	m := &Model{net: net, tok: tokenizer.New(tokens, types, merges), stop: map[int]bool{}, ctx: ctxSize}

	// Настраиваем verbosity до загрузки — чтобы подавить логи инициализации.
	llamacpp.SetVerbose(o.Verbose)

	// Пробуем подключить llama.cpp backend (активен только с -tags llamacpp).
	// Он берёт инференс на себя (CPU + Metal/CUDA/Vulkan), токенизатор остаётся Go.
	// При ошибке — молча откатываемся на чистый Go.
	if llm, lerr := llamacpp.Load(path, ctxSize, o.Threads); lerr == nil {
		m.llm = llm
		fmt.Fprintf(os.Stderr, "goqwen: бэкенд llama.cpp (GPU/CPU), ctx=%d\n", ctxSize)
	} else {
		fmt.Fprintf(os.Stderr, "goqwen: бэкенд чистый Go (CPU NEON), ctx=%d\n", ctxSize)
	}

	for _, t := range []string{"<|im_end|>", "<|endoftext|>"} {
		if id, ok := m.tok.ID(t); ok {
			m.stop[id] = true
		}
	}
	if id, ok := gguf.Int(f.Meta, "tokenizer.ggml.eos_token_id"); ok {
		m.stop[id] = true
	}
	id := func(t string) int {
		if v, ok := m.tok.ID(t); ok {
			return v
		}
		return -1
	}
	m.thinkOpen, m.thinkClose = id("<think>"), id("</think>")
	m.toolOpen, m.toolClose = id("<tool_call>"), id("</tool_call>")
	return m, nil
}

// LoadFromCatalog скачивает модель из встроенного каталога (если её ещё нет
// на диске) и загружает её. q == "" — рекомендуемое квантование.
func LoadFromCatalog(ctx context.Context, id string, q Quant, opts *Options, dl *DownloadOptions) (*Model, error) {
	path, err := Models.Download(ctx, id, q, dl)
	if err != nil {
		return nil, err
	}
	return Load(path, opts)
}

// Close останавливает фоновые воркеры пула и освобождает GPU-ресурсы.
// После вызова модель нельзя использовать.
func (m *Model) Close() {
	if m.llm != nil {
		m.llm.Free()
	}
	m.net.Pool.Close()
}

// Info возвращает сведения о модели.
func (m *Model) Info() Info {
	n := m.net
	return Info{
		Name: n.Name, Architecture: n.Arch, Layers: n.Layers, Dim: n.Dim, Heads: n.Heads,
		Vocab: n.Vocab, ContextSize: m.ctx, TrainContext: n.CtxTrain,
		WeightFormat: n.WeightFormat(), WeightBytes: int64(n.WeightBytes()),
		Threads: n.Pool.Threads(), SIMD: vec.Level(),
	}
}

// Tokenize разбивает текст на токены. Служебные токены вида <|im_start|>
// распознаются.
func (m *Model) Tokenize(text string) []int { return m.tok.Encode(text, true) }

// Detokenize собирает текст из токенов.
func (m *Model) Detokenize(tokens []int) string { return m.tok.Decode(tokens) }

// Embed возвращает вектор эмбеддинга для текста. Вектор L2-нормирован.
// Предназначен для моделей Qwen3-Embedding; на генеративных моделях
// технически работает, но смысла не имеет.
//
// Для задач поиска Qwen3-Embedding ожидает инструкцию перед запросом:
//
//	vec, _ := model.Embed(ctx, "Instruct: Retrieve relevant passages\nQuery: "+query)
//
// Для индексируемых документов достаточно чистого текста.
func (m *Model) Embed(ctx context.Context, text string) ([]float32, error) {
	tokens := m.tok.Encode(text, true)
	// Добавляем EOS-токен — его скрытое состояние используется как эмбеддинг (EOS pooling).
	if id, ok := m.tok.ID("<|endoftext|>"); ok {
		tokens = append(tokens, id)
	} else if id, ok := m.tok.ID("<|im_end|>"); ok {
		tokens = append(tokens, id)
	}
	if len(tokens) == 0 {
		return nil, errors.New("goqwen: пустой текст")
	}
	if len(tokens) >= m.ctx {
		return nil, ErrContextOverflow
	}

	// GPU-путь: используем llamacpp с embedding-контекстом.
	if m.llm != nil {
		if embCtx, err := m.llm.NewEmbeddingContext(); err == nil {
			defer embCtx.Free()
			for i, tok := range tokens {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				default:
				}
				if _, err := embCtx.Decode(int32(tok), i); err != nil {
					return nil, fmt.Errorf("goqwen: embed (gpu): %w", err)
				}
			}
			// GetEmbedding(0) — скрытое состояние последнего декодированного токена.
			raw := embCtx.GetEmbedding(0)
			if raw != nil {
				emb := make([]float32, len(raw))
				copy(emb, raw)
				l2Normalize(emb)
				return emb, nil
			}
		}
	}

	// CPU-путь (чистый Go).
	state := m.net.NewState(m.ctx)
	for _, tok := range tokens[:len(tokens)-1] {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		if _, err := state.Eval(tok, false); err != nil {
			return nil, fmt.Errorf("goqwen: embed: %w", err)
		}
	}
	emb, err := state.EvalEmbed(tokens[len(tokens)-1])
	if err != nil {
		return nil, fmt.Errorf("goqwen: embed: %w", err)
	}
	l2Normalize(emb)
	return emb, nil
}

// rerankSystemPrompt — системный промпт Qwen3-Reranker (официальный).
const rerankSystemPrompt = "Judge whether the Document meets the requirements based on the Query and the Instruct provided. Note that the answer can only be \"yes\" or \"no\"."

// Rerank оценивает релевантность документа запросу и возвращает оценку [0, 1]:
// ближе к 1 — документ отвечает на запрос, ближе к 0 — не отвечает.
//
// Метод рассчитан на модели Qwen3-Reranker. task описывает задачу поиска;
// если пустая строка — используется стандартная для семантического поиска.
//
//	score, _ := reranker.Rerank(ctx, "", query, doc)
//	if score > 0.5 { /* релевантен */ }
func (m *Model) Rerank(ctx context.Context, task, query, document string) (float32, error) {
	if task == "" {
		task = "Given a web search query, retrieve relevant passages that answer the query"
	}

	// Формируем промпт по официальному шаблону Qwen3-Reranker.
	var b promptBuilder
	b.ctl("<|im_start|>system\n")
	b.text(rerankSystemPrompt)
	b.ctl("<|im_end|>\n<|im_start|>user\n")
	b.text("<Instruct>: " + task + "\n<Query>: " + query + "\n<Document>: " + document)
	b.ctl("<|im_end|>\n<|im_start|>assistant\n<think>\n\n</think>\n")

	tokens := m.encode(b.segs)
	if len(tokens) == 0 {
		return 0, errors.New("goqwen: rerank: пустой промпт")
	}
	if len(tokens) >= m.ctx {
		return 0, ErrContextOverflow
	}

	yesID, hasYes := m.tok.ID("yes")
	noID, hasNo := m.tok.ID("no")
	if !hasYes || !hasNo {
		return 0, errors.New("goqwen: rerank: токены \"yes\"/\"no\" не найдены в словаре — модель не является Qwen3-Reranker")
	}

	rerankScore := func(logits []float32) float32 {
		return float32(1 / (1 + math.Exp(-float64(logits[yesID]-logits[noID]))))
	}

	// GPU-путь.
	if m.llm != nil {
		if rrCtx, err := m.llm.NewContext(); err == nil {
			defer rrCtx.Free()
			for i, tok := range tokens[:len(tokens)-1] {
				select {
				case <-ctx.Done():
					return 0, ctx.Err()
				default:
				}
				if _, err := rrCtx.Decode(int32(tok), i); err != nil {
					return 0, fmt.Errorf("goqwen: rerank (gpu): %w", err)
				}
			}
			logits, err := rrCtx.Decode(int32(tokens[len(tokens)-1]), len(tokens)-1)
			if err != nil {
				return 0, fmt.Errorf("goqwen: rerank (gpu): %w", err)
			}
			return rerankScore(logits), nil
		}
	}

	// CPU-путь (чистый Go).
	state := m.net.NewState(m.ctx)
	for _, tok := range tokens[:len(tokens)-1] {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		default:
		}
		if _, err := state.Eval(tok, false); err != nil {
			return 0, fmt.Errorf("goqwen: rerank: %w", err)
		}
	}
	logits, err := state.Eval(tokens[len(tokens)-1], true)
	if err != nil {
		return 0, fmt.Errorf("goqwen: rerank: %w", err)
	}
	return rerankScore(logits), nil
}

func l2Normalize(v []float32) {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return
	}
	inv := float32(1 / math.Sqrt(sum))
	for i := range v {
		v[i] *= inv
	}
}

// Ask — самый короткий путь: один вопрос, один ответ, без истории.
func (m *Model) Ask(ctx context.Context, prompt string) (string, error) {
	resp, err := m.NewChat(nil).Send(ctx, prompt)
	if err != nil {
		return "", err
	}
	return resp.Content, nil
}

// Complete продолжает произвольный текст без шаблона диалога («сырое»
// завершение). onText (может быть nil) получает текст по мере генерации.
func (m *Model) Complete(ctx context.Context, prompt string, s *Sampling, onText func(string)) (string, error) {
	tokens := m.tok.Encode(prompt, true)
	if len(tokens) == 0 {
		return "", errors.New("goqwen: пустой промпт")
	}
	if len(tokens) >= m.ctx {
		return "", ErrContextOverflow
	}
	g := &generator{model: m, state: m.net.NewState(m.ctx), sampler: newSampler(s)}
	out, err := g.run(ctx, tokens, onText)
	if err != nil {
		return "", err
	}
	return out.raw, nil
}

// Embed возвращает вектор эмбеддинга для текста. Вектор L2-нормирован.
// Предназначен для моделей Qwen3-Embedding; на генеративных моделях
// технически работает, но смысла не имеет.
//
// Для задач поиска Qwen3-Embedding ожидает инструкцию перед запросом:
//
//	vec, _ := model.Embed(ctx, "Instruct: Retrieve relevant passages\nQuery: "+query)
//
// Для индексируемых документов достаточно чистого текста.
func (m *Model) Embed(ctx context.Context, text string) ([]float32, error) {
	tokens := m.tok.Encode(text, true)
	// Добавляем EOS-токен — его скрытое состояние используется как эмбеддинг (EOS pooling).
	if id, ok := m.tok.ID("<|endoftext|>"); ok {
		tokens = append(tokens, id)
	} else if id, ok := m.tok.ID("<|im_end|>"); ok {
		tokens = append(tokens, id)
	}
	if len(tokens) == 0 {
		return nil, errors.New("goqwen: пустой текст")
	}
	if len(tokens) >= m.ctx {
		return nil, ErrContextOverflow
	}

	// GPU-путь: используем llamacpp с embedding-контекстом.
	if m.llm != nil {
		if embCtx, err := m.llm.NewEmbeddingContext(); err == nil {
			defer embCtx.Free()
			for i, tok := range tokens {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				default:
				}
				if _, err := embCtx.Decode(int32(tok), i); err != nil {
					return nil, fmt.Errorf("goqwen: embed (gpu): %w", err)
				}
			}
			// Сначала пробуем llama_get_embeddings_seq — работает для моделей
			// с pooling_type != NONE (Qwen3-Embedding: LAST-пулинг).
			// Fallback: llama_get_embeddings_ith — для pooling_type == NONE.
			raw := embCtx.GetEmbeddingSeq(0)
			if raw == nil {
				raw = embCtx.GetEmbedding(0)
			}
			if raw != nil {
				emb := make([]float32, len(raw))
				copy(emb, raw)
				l2Normalize(emb)
				return emb, nil
			}
		}
	}

	// CPU-путь (чистый Go).
	state := m.net.NewState(m.ctx)
	for _, tok := range tokens[:len(tokens)-1] {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		if _, err := state.Eval(tok, false); err != nil {
			return nil, fmt.Errorf("goqwen: embed: %w", err)
		}
	}
	emb, err := state.EvalEmbed(tokens[len(tokens)-1])
	if err != nil {
		return nil, fmt.Errorf("goqwen: embed: %w", err)
	}
	l2Normalize(emb)
	return emb, nil
}

// rerankSystemPrompt — системный промпт Qwen3-Reranker (официальный).
const rerankSystemPrompt = "Judge whether the Document meets the requirements based on the Query and the Instruct provided. Note that the answer can only be \"yes\" or \"no\"."

// Rerank оценивает релевантность документа запросу и возвращает оценку [0, 1].
// Метод рассчитан на модели Qwen3-Reranker.
func (m *Model) Rerank(ctx context.Context, task, query, document string) (float32, error) {
	if task == "" {
		task = "Given a web search query, retrieve relevant passages that answer the query"
	}

	type promptBuilder struct{ s string }
	pb := &promptBuilder{}
	add := func(s string) { pb.s += s }

	add("<|im_start|>system\n" + rerankSystemPrompt + "<|im_end|>\n")
	add("<|im_start|>user\n")
	add("<Instruct>: " + task + "\n")
	add("<Query>: " + query + "\n")
	add("<Document>: " + document + "\n")
	add("<|im_end|>\n")
	add("<|im_start|>assistant\n<think>\n\n</think>\n")

	tokens := m.tok.Encode(pb.s, true)
	if len(tokens) == 0 {
		return 0, errors.New("goqwen: пустой промпт rerank")
	}
	if len(tokens) >= m.ctx {
		return 0, ErrContextOverflow
	}

	yesID, hasYes := m.tok.ID("yes")
	noID, hasNo := m.tok.ID("no")
	if !hasYes || !hasNo {
		return 0, errors.New("goqwen: токены yes/no не найдены в словаре")
	}

	rerankScore := func(logits []float32) float32 {
		return float32(1 / (1 + math.Exp(-float64(logits[yesID]-logits[noID]))))
	}

	// GPU-путь.
	if m.llm != nil {
		if rrCtx, err := m.llm.NewContext(); err == nil {
			defer rrCtx.Free()
			var logits []float32
			for i, tok := range tokens {
				select {
				case <-ctx.Done():
					return 0, ctx.Err()
				default:
				}
				l, err := rrCtx.Decode(int32(tok), i)
				if err != nil {
					return 0, fmt.Errorf("goqwen: rerank (gpu): %w", err)
				}
				logits = l
			}
			if logits != nil {
				return rerankScore(logits), nil
			}
		}
	}

	// CPU-путь.
	state := m.net.NewState(m.ctx)
	var logits []float32
	for _, tok := range tokens {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		default:
		}
		l, err := state.Eval(tok, true)
		if err != nil {
			return 0, fmt.Errorf("goqwen: rerank: %w", err)
		}
		logits = l
	}
	if logits == nil {
		return 0, errors.New("goqwen: rerank: нет логитов")
	}
	return rerankScore(logits), nil
}

func l2Normalize(v []float32) {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return
	}
	inv := float32(1 / math.Sqrt(sum))
	for i := range v {
		v[i] *= inv
	}
}
