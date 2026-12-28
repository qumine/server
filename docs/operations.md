# Console and status

Startup logs are available through kubectl. For player counts and console commands, enable the agent's private API.

See also [storage and restarts](worlds.md), [backups](backups.md), [logs and metrics](monitoring.md) and [troubleshooting](troubleshooting.md).

## Watch startup

```sh
kubectl -n games logs -f survival-server-0 -c server
```

If the container restarted, use `--previous` instead of `-f` to read the last attempt. [Installation diagnostics](status.md#installation-diagnostics) tell a cached start from a download or a failed check.

## Enable the management API

Create a Secret with the key `token` in the server's namespace. This generates a token with OpenSSL and keeps it out of your shell history.

```sh
openssl rand -hex 32 | kubectl -n games create secret generic survival-agent --from-file=token=/dev/stdin
```

Add the Secret's name to your values and [apply the change](customize.md#apply-your-changes).

```yaml
agentTokenSecret: survival-agent
```

Treat the token like an administrator password: it gives access to files and the console. Let only administrators read the Secret, keep port 8080 private and restrict access to the Pod. The game and its plugins share the container with the agent, so run only code you trust.

## Read status

Forward the management port and leave this terminal open.

```sh
kubectl -n games port-forward pod/survival-server-0 18080:8080
```

In a second terminal with curl 7.76+ and OpenSSL, define a helper that passes the token to curl through standard input.

```sh
agent() {
  kubectl -n games get secret survival-agent -o jsonpath='{.data.token}' |
    openssl base64 -d -A |
    tr -d '\r\n' |
    awk '{print "Authorization: Bearer " $0}' |
    curl --fail-with-body --silent --show-error --header @- "$@"
}

agent http://127.0.0.1:18080/v1/status
```

Look for `state`, `players.online` and `players.max`. The list of names can be partial, and [tick readings](status.md#game-measurements) depend on the server software.

## Send a command

Send one command without the leading slash. HTTP 204 only confirms that the command was sent. Read the game's reply in the logs.

```sh
agent -H 'Content-Type: application/json' \
  --data '{"command":"list"}' http://127.0.0.1:18080/v1/console
agent 'http://127.0.0.1:18080/v1/logs?tail=20'
```

Stop port-forwarding with Ctrl+C. If the token leaks, change the Secret. The agent rereads the mounted file every five seconds, once Kubernetes has updated it.

The [HTTP API](api.md#http-api) also covers files and backups.
