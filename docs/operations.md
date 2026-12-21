# Console and status

The agent supervises the game inside the Pod. The default Service exposes the game port only. Use kubectl to read startup logs, or enable the authenticated agent API when you need player counts and console commands.

For daily tasks see [storage and restarts](worlds.md), [backups](backups.md), [logs and metrics](monitoring.md) or [troubleshooting](troubleshooting.md).

## Watch startup

```sh
kubectl -n games logs -f survival-server-0 -c server
```

If the container has restarted, add `--previous` instead of `-f` to read the previous attempt. The [installation diagnostics](status.md#installation-diagnostics) explain the difference between a cached installation, a download and an integrity failure.

## Enable the management API

Create a Secret in the game's namespace with a key called `token`. Use an existing namespace and OpenSSL. Grant access to this Secret only to administrators. Generate a token without putting it in shell history.

```sh
openssl rand -hex 32 | kubectl -n games create secret generic survival-agent --from-file=token=/dev/stdin
```

Add the Secret name to your existing values and [apply the change](customize.md#apply-your-changes).

```yaml
agentTokenSecret: survival-agent
```

Treat the token like an administrator password. It allows file access and console commands. Keep port 8080 private and restrict access to the Pod. The game process and its plugins share the container, so only run trusted code.

## Read status

Forward the management port to your computer. Leave this terminal open.

```sh
kubectl -n games port-forward pod/survival-server-0 18080:8080
```

In a second terminal with curl 7.76+ and OpenSSL, define a helper that passes the authorization header on standard input.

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

Look for `state`, `players.online` and `players.max`. A roster can be partial. Available tick and memory readings vary by runtime. See [game measurements](status.md#game-measurements).

## Send a command

For a running Paper server, send a single command without the leading slash. A successful request returns HTTP 204. Check the logs for the game's reply.

```sh
agent -H 'Content-Type: application/json' \
  --data '{"command":"list"}' http://127.0.0.1:18080/v1/console
agent 'http://127.0.0.1:18080/v1/logs?tail=20'
```

Stop port-forwarding with Ctrl+C. If a token is disclosed, rotate the Secret. The agent re-reads the mounted file every five seconds, after Kubernetes has updated the mount.

See the [HTTP API](api.md#http-api) for file operations, preconditions and backups.
