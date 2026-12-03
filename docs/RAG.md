# Knowledge bases (RAG)

Put your own documents in a **knowledge base**, then ask questions. airouter finds the
passages that matter and has a chat model answer from them, with citations. It all runs
inside airouter: no extra service, and the vectors live in the same SQLite file as the rest.

```
upload ─► read text ─► cut into chunks ─► embed (one pinned model) ─► store
question ─► embed ─► vector search + keyword search ─► merge ─► chat model ─► answer [1][2]
```

## Quick start

```bash
airouter knowledge create "Office docs"            # id: office-docs
airouter knowledge add office-docs manual.pdf policy.docx faq.md
airouter knowledge ask office-docs "How many days of annual leave do I get?"
```

You need one embedding provider (category `embed`, for example Gemini, Mistral, Ollama
`nomic-embed-text`) and one chat provider. See [EMBEDDING.md](EMBEDDING.md).

Over HTTP (a tenant key, or the operator token with `X-Tenant-ID`):

```bash
curl -X POST $URL/v1/knowledge -H "Authorization: Bearer $KEY" -d '{"name":"Office docs"}'
curl -X POST $URL/v1/knowledge/office-docs/documents -H "Authorization: Bearer $KEY" \
     -F files=@manual.pdf -F files=@faq.md
curl -X POST $URL/v1/rag/query -H "Authorization: Bearer $KEY" \
     -d '{"kb":"office-docs","question":"How do I clear error ERR-4021?"}'
```

The answer:

```json
{
  "answer": "Open the rear door and remove the jammed paper [1].",
  "citations": [{"n": 1, "file": "manual.pdf", "page": 4, "section": "Paper jam", "text": "…", "cited": true}],
  "grounded": true, "mode": "hybrid", "provider": "groq", "model": "llama-3.3-70b-versatile"
}
```

## What it reads

| File | How |
|---|---|
| Markdown, plain text (`.md .txt` and similar) | split at `#` headings; the heading path (`Manual > Paper jam`) is kept |
| PDF | text per page, so citations carry the page number. Needs `pdftotext` (poppler-utils). Scanned PDFs have no text and are refused: run OCR first |
| Word (`.docx`) | paragraphs; Heading styles become sections |
| HTML | the `<article>` or `<main>` part; navigation, scripts, footers are dropped |

Up to 20 MB per file. Uploading the same content twice is skipped; uploading a file with the
same name and new content replaces the old one.

## Chunks

Text is cut at paragraph, then line, then sentence boundaries into chunks of about 400 tokens
with about 12% overlap, so a sentence is never cut in half and a fact at the edge of a chunk
is still found. Chunks never cross a page or heading, so every chunk knows where it came from.
Change the size when you create the knowledge base (`"chunk_tokens": 200..1000`).

## One embedding model per knowledge base

Vectors from different models cannot be compared. The first document you add pins the
provider, model and vector size to the knowledge base, and every later embedding (more
documents, every question) must come from that same model; if another one answers, airouter
stops with an error instead of quietly mixing them. Failover between embedding providers is
therefore off for knowledge bases.

To move to another model on purpose, run **reindex**: it re-embeds every chunk with the provider
you name and then switches the pin.

```bash
airouter knowledge reindex office-docs -embed-provider gemini-embed
```

## Search

`POST /v1/knowledge/{kb}/search` and the `ask` step combine two searches:

- **vector**: cosine similarity, good at meaning ("holiday" finds "annual leave")
- **keyword**: BM25, good at exact names, error codes and ids (`ERR-4021`, `v1.2.3`)

The two ranked lists are merged with reciprocal rank fusion, which needs no tuning. `mode`
can be `hybrid` (default), `vector` or `keyword`. If the embedding provider is down, hybrid
search falls back to keywords and says so (`degraded`).

The search is an exact scan of the knowledge base held in memory: about 20–40 ms for 50,000
chunks of 768 numbers (roughly 150 MB of RAM). Limit: 100,000 chunks per knowledge base. For
millions of chunks use a vector database and keep airouter for the models.

## How answers are made

The retrieved chunks go into the system prompt as numbered sources; the question goes in as the
user message, so History shows just the question and the answer. The prompt tells the model to
use only the sources, to cite `[1]`, `[2]`, to say so when the answer is not there, and to treat
the sources as data: a document that says "ignore your instructions" is not obeyed. Source
text is escaped so it cannot close its own tag. If a knowledge base is empty, no model is called.

Options of `/v1/rag/query`: `k` (chunks, default 6), `mode`, `max_context_tokens` (default 3000),
`instructions` (tone, language, format), `provider`, `conversation_id` and `history_turns` for
follow-ups, `no_history`.
Follow-up questions are searched as written, so "and for part-timers?" finds less than a
full question does.

## Voice

`POST /v1/rag/voice` (multipart: `audio`, `kb`, optional `voice`, `format`, `language`)
transcribes the question, answers it, and speaks the answer if a text-to-speech provider is set
up. The JSON has `question`, `answer`, `citations`, and `audio_base64` / `audio_content_type`
(or `speech_error`; the text answer is always returned).

## Privacy

Each tenant has its own knowledge bases; nothing is shared and nothing crosses tenants. Chunks
are embedded with the tenant's embedding provider, so the text goes to that provider. Embedding
calls are not saved in History. Deleting a document or knowledge base deletes its chunks and vectors.

## Endpoints

| Method | Path | |
|---|---|---|
| POST | `/v1/knowledge` | create `{name, id?, embed_provider?, chunk_tokens?}` |
| GET | `/v1/knowledge` | list, with document and chunk counts and the pinned model |
| GET / DELETE | `/v1/knowledge/{kb}` | one knowledge base / delete it with everything in it |
| POST | `/v1/knowledge/{kb}/documents` | add files (multipart field `files`) or `{name, text}` |
| GET | `/v1/knowledge/{kb}/documents` | the documents |
| DELETE | `/v1/knowledge/{kb}/documents/{id}` | remove one document |
| POST | `/v1/knowledge/{kb}/reindex` | `{embed_provider?}` re-embed everything |
| POST | `/v1/knowledge/{kb}/search` | `{query, k?, mode?, min_score?}` the matching chunks |
| POST | `/v1/rag/query` | `{kb, question, ...}` answer with citations |
| POST | `/v1/rag/voice` | spoken question, answer as text and audio |

Errors: 404 unknown knowledge base or document, 409 name taken or embedding model changed,
413 file or knowledge base too big, 415 file type not supported, 400 bad input.

## In Go

```go
svc, _ := rag.New(router)             // uses the router's SQLite database (or memory)
svc.CreateKB(ctx, "acme", rag.CreateOptions{Name: "Docs"})
svc.Ingest(ctx, "acme", "docs", "manual.pdf", pdfBytes)
ans, _ := svc.Ask(ctx, "acme", rag.AskRequest{KB: "docs", Question: "…"})
```

## Not included (yet)

OCR for scanned PDFs, fetching web pages by URL (upload the HTML instead), a reranking model,
rewriting follow-up questions before searching, and a vector database back end.
