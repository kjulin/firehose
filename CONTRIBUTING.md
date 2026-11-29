# Contributing

The backlog is the [issue tracker](https://github.com/kjulin/firehose/issues). Changes to firehose go through pull requests that firehose itself handles, under the policy in [`.firehose.yml`](.firehose.yml).

## Development

```
go test ./...
FIREHOSE_LIVE_CLAUDE=1 go test ./internal/runner/claudecode/ -run Live      # real CLI, costs a few cents
```
