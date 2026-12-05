# Kynon Go SDK

A Go client for the Kynon API, generated from the platform's public contract (`contract/public-api.json`), with a
hand-written core for sign-in, retries, typed errors, pagination and the chat stream. Standard library only; Go 1.23+.

```
go get github.com/GenAI-Resonance/kynon-sdks/go
```

```go
import kynon "github.com/GenAI-Resonance/kynon-sdks/go"

client, err := kynon.New(kynon.WithBaseURL("https://kynon.example.com")) // the key from KYNON_API_KEY

page, err := client.Sessions.List(ctx, &kynon.SessionsListParams{Limit: kynon.Ptr(int64(20))})

for session, err := range client.Sessions.ListAll(ctx, nil) { // every page, as the loop needs it
    if err != nil { return err }
    fmt.Println(session.SessionID, session.Title)
}

for ev, err := range client.Chat.Stream(ctx, &kynon.StreamChatRequest{Query: "hello"}) {
    if err != nil { return err } // a *kynon.StreamInterruptedError names the turn; a turn is never re-sent
    switch e := ev.(type) {
    case *kynon.MessageEvent:
        fmt.Print(e.Content)
    case *kynon.ToolStartEvent:
        fmt.Println("calling", e.Name)
    case *kynon.UnknownEvent: // a type this SDK does not know yet
    }
}
```

* **Auth.** An API key (`KYNON_API_KEY`, or `WithAPIKey`) acts as its member. A person signs in with
  `client.SignIn(ctx, email, password, totpCode)`; the client keeps and renews the tokens (a refresh is single-flight: a
  refresh token presented twice reads as theft). A key on a route that needs a person is `ErrKeyNotAllowed`; an account
  with SSO makes its SDK key in the console.
* **Errors.** Every error is a `*kynon.APIError` (`Status`, `Code`, `Message`, the server's own words), a
  `*ConnectionError`, a `*ResponseShapeError` or a `*StreamInterruptedError`. Test the kind with `errors.Is(err,
  kynon.ErrNotFound)`: `ErrBadRequest`, `ErrAuthentication`, `ErrTotpRequired`, `ErrPermission`, `ErrKeyNotAllowed`,
  `ErrTermsNotAccepted`, `ErrNotFound`, `ErrConflict`, `ErrRateLimited`, `ErrServer`.
* **Retries.** A GET, PUT or DELETE, and a POST the contract marks safe to repeat (or that carries an `Idempotency-Key`,
  which the SDK sends for an agent run), is retried on a connection failure, 429 and 503, waiting what `Retry-After`
  says. A POST that creates (a chat turn, a session) is never retried.
* **Nil means not sent.** Optional fields and parameters are pointers (`kynon.Ptr`); unknown fields in an answer are ignored,
  so an older SDK keeps working against a newer server.
* Every operation is `client.<Resource>.<Method>(ctx, ...)`, named by the contract (`Sessions.List`, `Agents.Runs.Create`).

## Versions

The SDK has its own semantic version (`kynon.Version`, from 0.2.0) and declares the API versions it supports:
`kynon.SupportedAPI` (`>=0.139,<1.0`; the API only adds in minor versions, so a newer minor is fine).
`client.CheckAPIVersion(ctx)` returns the server's API version and an `*UnsupportedAPIError` outside that range.

| SDK | Supported API | First backend serving the minimum |
|---|---|---|
| 0.2.0 | >=0.139, <1.0 | kynon-backend 8.2.5 |

Tags are `go/vX.Y.Z`.

## Development

`python3 scripts/generate.py` regenerates `gen_*.go` from `contract/public-api.json` (standard-library Python);
`--check` is the drift check (a test and CI run it). OpenAPI Generator's Go output does not compile on this contract
(sdk-design §5.1), so the generator is ours. The contract is the backend's `docs/contracts/public-api.json` at a commit:
copy it to the repository's `contract/` and run `scripts/sync_contract.py`. Tests: `./.dev.sh go test ./...` (the pinned
official `golang` image). The live scenario every SDK runs is `live/scenario.json`; this SDK's runner is `cmd/livegate`.
Licensed under Apache-2.0 (the repository's `LICENSE`).
