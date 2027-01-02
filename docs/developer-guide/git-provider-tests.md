# Testing Git Provider Integrations

Code that calls a Git provider's API or parses its webhooks (`util/webhook/`, `applicationset/webhook/`, `applicationset/services/scm_provider/`, `applicationset/services/pull_request/`) must be tested with responses and webhooks recorded from the real provider. Cloning uses the Git protocol and is tested with local repositories (see [E2E Tests](test-e2e.md)).

Hand-written mocks encode their author's expectations: when Bitbucket Cloud's diffstat API started returning `410 Gone`, the hand-built response ignored the request and no test failed ([#31811](https://github.com/argoproj/argo-cd/issues/31811)).

## Which source to use

| Provider | Record from | Examples |
| --- | --- | --- |
| Free hosted account available | Your own repository on it | GitHub, GitLab.com, Bitbucket Cloud, Azure DevOps Services |
| Paid only, or closed to new accounts | Its API reference or example payloads | Bitbucket Data Center, AWS CodeCommit |

GitHub Enterprise Server shares github.com's API and client: record from github.com, and use the Enterprise docs only where it differs. For providers called through an SDK mocked with mockery, such as AWS CodeCommit, build the mock return values from the API reference and link it in the test.

## Recording

1. **Create a public repository**, plus a private one if authentication is involved. Set `git config user.name "Test User"` and `git config user.email "test-user@example.com"`.
2. **Make one commit or push per case**, for example: a modified, added, removed and renamed file, a new and deleted branch, a force push, a tag, an empty commit, and a second page of results (use a small page size, such as Bitbucket's `pagelen=1`).
3. **Record** with exactly the URL and query the production code sends, without `curl -f`, which discards error bodies. For webhooks, save only the body; most providers show recent deliveries in the webhook settings.

    ```bash
    curl -s "https://api.bitbucket.org/2.0/repositories/<owner>/<repo>/diffstat/<after>..<before>?topic=false" \
      | jq . > util/webhook/testdata/bitbucket-cloud-diffstat/<after>..<before>.json
    ```

4. **Anonymize** names, emails, account and organization IDs, webhook secrets and UUIDs. Keep the structure, field names, order and `null` values.

    > [!WARNING]
    > Never commit a token, even an expired one.

5. **Add a `README.md`** listing, per file, the request URL, API version, date and public repository, and for webhooks the headers Argo CD reads (event type, signature or token, secrets replaced), which the tests set on the request. Mark files from a private repository, since others can't repeat them.

## Using the recordings

Serve the recorded bytes and let the production code decode them:

```go
body, err := os.ReadFile("testdata/bitbucket-cloud-diffstat/" + spec + ".json")
if err != nil {
	return nil, err
}
return httpmock.NewBytesResponse(http.StatusOK, body), nil
```

Don't round-trip a recording through a struct; that hides wrong JSON tags. Serve each recording only for its request, return `404` otherwise, and assert the request's path, query and authentication header. See `applicationset/services/scm_provider/testdata/data.go`.

Cases a real repository can't produce, such as malformed responses or a pagination link to another host, may be hand-written; mark each in the test and say why.

In the PR description, list the recorded files, their repository and API version, and the hand-written cases.
