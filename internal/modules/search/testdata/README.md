# Search fixtures

## meeting_case.json

The owner's `q=meeting` case, used by `TestQualityCase_OwnerMeeting`: the query and six chunk
texts with their vectors, recorded once from the Compose embeddings server
(`ibm-granite/granite-embedding-278m-multilingual`, 768 dimensions). Each chunk was the only text
of its own upload. Without the quality filter, the 3-character OCR fragment `Ö i` ranks second
(score 0.630) right below the one relevant chunk (0.663).

The texts live in `meeting_case.input.json`. **They must contain no personal data** (no names,
emails, phone numbers or CV text). Do not edit `meeting_case.json` by hand; re-record it:

    docker compose up -d embeddings
    go run ./internal/modules/search/testdata/record \
      -in internal/modules/search/testdata/meeting_case.input.json \
      -out internal/modules/search/testdata/meeting_case.json

Re-recording with another embedding model changes the scores; the test's assertions
(`Ö i` second without the filter, only the relevant chunk at `minScore=0.6`) may then need new values.
