package de.maxhenkel.voicechat.voice.server;

import java.util.UUID;
import java.util.concurrent.ConcurrentHashMap;
import java.util.Map;

public final class Server {
    public static final UUID legacy = new UUID(0, 1);
    private final Map<UUID, Object> byConnectionId = new ConcurrentHashMap<>();
    private final Map<UUID, Object> byPlayer = new ConcurrentHashMap<>();

    public Server() {
        byPlayer.put(legacy, new Object());
        byPlayer.put(new UUID(0, 2), new Object());
        byConnectionId.put(new UUID(0, 3), new Object());
    }

    public Server getConnectionSecrets() { return this; }
    public void close() {}
}
