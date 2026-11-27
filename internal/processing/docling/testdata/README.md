# docling-serve fixtures

Recorded from a live container: `quay.io/docling-project/docling-serve-cpu:v1.40.0`
(docling-serve 1.40.0, docling 2.153.0; native arm64, port 5001). Verified against the
container's own `/openapi.json`. Do not edit the JSON by hand; re-record instead.

## Endpoints

| Purpose | Request |
|---|---|
| Health | `GET /health` -> `200 {"status":"ok"}` (never needs a key; `/ready` also exists) |
| Submit convert | `POST /v1/convert/file/async` (multipart) |
| Submit chunk | `POST /v1/chunk/hybrid/file/async` (multipart) |
| Poll | `GET /v1/status/poll/{task_id}?wait=<seconds>` (`wait` is optional) |
| Result | `GET /v1/result/{task_id}` |

Auth: when the server has `DOCLING_SERVE_API_KEY` set, every endpoint except `/health`
needs header `X-Api-Key: <key>` (missing or wrong -> `401 {"detail":"Unauthorized"}`).
An empty `DOCLING_SERVE_API_KEY` crashes startup (pydantic validation error), so
docker-compose unsets it when `DOCLING_API_KEY` is empty.

Results are single-use: the first `GET /v1/result/{id}` returns the payload, the next
returns `404 {"detail":"Task result not found. Please wait for a completion status."}`.
The same 404 is returned while the task is not finished yet.

## Convert (Markdown + DoclingDocument)

Multipart fields used (all verified in the OpenAPI schema):

- `files` - the file part (required; field name is `files`, plural). The filename of the part decides the format.
- `to_formats` - repeat the field: `to_formats=md`, `to_formats=json`.
- Optional: `do_ocr` (default true), `force_ocr`, `ocr_lang`, `pdf_backend`, `table_mode`, `do_table_structure`, `document_timeout`, `page_range`, `image_export_mode`.

Submit/poll response (`submit.json`, `status_pending.json`, `status_success.json`):
`task_id`, `task_type` (`convert` or `chunk`), `task_status` (`pending`, `started`, `success`, `failure`),
`task_position` (queue position while pending, else null), `task_meta`, `error_message`, `failure`.
A task whose status is `success` may still hold a failed or skipped document: always check the result status.

Result (`result.json`):

- `status` - `success` | `partial_success` | `failure` | `skipped`; `errors[]` (`component_type`, `module_name`, `error_message`, `category`, `page_no`).
- Markdown: `document.md_content` (string).
- DoclingDocument: `document.json_content` (object; `schema_name` = `DoclingDocument`, `version` 1.12.0, with `texts`, `pages`, `body`, ...). Pages are keyed by page number string under `document.json_content.pages`.
- `document.filename`, `processing_time`, `timings`, `confidence`.

Unsupported upload (`result_unsupported.json`, a random `.bin` file): the poll status is
still `success`; the result has `status: "skipped"`, `document.md_content` and `json_content` null and
`errors[0].category = "policy"`, message `File format not allowed: blob.bin`.
Corrupt PDF (`result_failure.json`): poll status `success`, result `status: "failure"`,
`errors[0].category = "backend_failure"`. Note: a `.zip` upload is NOT rejected; docling unpacks it and converts the entries inside.

## Chunks come from a separate endpoint

`POST /v1/convert/file/async` accepts `to_formats=chunks` and `chunking_preset`, but in v1.40.0 the
result then contains no chunks (verified). Chunks are only returned by
`POST /v1/chunk/hybrid/file/async` (`/v1/chunk/hierarchical/file/async` also exists).

Chunk multipart fields:

- `files` - the file part (required).
- `include_converted_doc=true` - adds the converted DoclingDocument to the result as `documents[0].content.json_content`. `md_content` is NOT filled (the chunk endpoint has no `to_formats`), so Markdown needs the convert call.
- `chunking_tokenizer=ibm-granite/granite-embedding-278m-multilingual`
- `chunking_max_tokens=512`
- Optional: `chunking_merge_peers` (default true), `chunking_include_raw_text`, `chunking_use_markdown_tables`; conversion options are prefixed `convert_` (e.g. `convert_do_ocr`).

The per-document processing limit (seconds, a number) is `document_timeout` on the convert endpoint and `convert_document_timeout` on the chunk endpoint; docling-serve caps it with `DOCLING_SERVE_MAX_DOCUMENT_TIMEOUT`.

The `granite_embedding_278m` preset (sent as `convert_chunking_preset`) is accepted but has no effect on this endpoint:
token counts were identical to a request without it (110/101, MiniLM default tokenizer) and differ from the explicit tokenizer (120/118).
So the explicit tokenizer + max_tokens options are used. The tokenizer is downloaded from Hugging Face on first use (cached in the `docling_cache` volume).

Result (`chunk_result.json`; status files `chunk_submit.json`, `chunk_status_success.json`):

- `chunks[]` ordered by `chunk_index`
  - `chunks[i].text` - contextualized chunk text (heading line first, then body)
  - `chunks[i].headings` - array of strings (heading path), may be null
  - `chunks[i].page_numbers` - array of ints (1-based), may be null
  - `chunks[i].num_tokens`, `chunks[i].doc_items` (refs such as `#/texts/2`), `chunks[i].metadata`, `chunks[i].raw_text` (null unless `chunking_include_raw_text`), `chunks[i].captions`
- `documents[0].content.json_content` - DoclingDocument (with `include_converted_doc=true`); `documents[0].status`
- `processing_time`

Plan for the client: submit convert (md + json) and chunk as two tasks, or use only the chunk task for the DoclingDocument and the convert task for Markdown.
Both read the file independently; the file is converted twice.

## Task polling note

`?wait=` long-polls only briefly in practice; keep a polling loop with a sleep and a deadline.

## sample.pdf

A 2-page, text-layer PDF (about 2.4 KB): title, `1. Ingestion` on page 1, `2. Conversion and Search` on page 2.
Written by `gen/main.go`, which emits a hand-assembled PDF 1.4 (Helvetica / Helvetica-Bold, no dependencies):

    cd internal/processing/docling/testdata && go run ./gen sample.pdf

Docling reads it without OCR; the title is detected as a section header (`## Archio Document Processing Guide`).

## Re-recording

    docker compose up -d docling
    curl -s localhost:5001/v1/convert/file/async -F files=@sample.pdf -F to_formats=md -F to_formats=json
    curl -s localhost:5001/v1/chunk/hybrid/file/async -F files=@sample.pdf \
      -F chunking_tokenizer=ibm-granite/granite-embedding-278m-multilingual -F chunking_max_tokens=512 -F include_converted_doc=true

`status_pending.json` was captured by submitting three jobs in a row (two workers) and polling the third at once.
