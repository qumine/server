package io.qumine.probe;

import java.lang.reflect.Field;
import java.lang.reflect.Method;
import java.util.HashSet;
import java.util.Map;
import java.util.Set;
import java.util.UUID;

/**
 * Observe only public UDP header IDs. Never traverse the values of SVC's
 * session maps. Both loaders and Bukkit maintain concurrent key sets.
 */
public final class Voice {
    private static volatile Object current;

    public static synchronized void start(Object server) {
        try {
            current = server;
            Thread observer = new Thread(() -> observe(server), "QuMine voice IDs");
            observer.setDaemon(true);
            observer.setContextClassLoader(null);
            observer.start();
        } catch (Throwable ignored) {
            current = null;
        }
    }

    public static synchronized void stop(Object server) {
        if (server == current) {
            current = null;
            Hooks.publish("voice \n");
        }
    }

    private static Set<?> keys(Object source, String fieldName) throws Exception {
        Field field = source.getClass().getDeclaredField(fieldName);
        field.setAccessible(true);
        return ((Map<?, ?>) field.get(source)).keySet();
    }

    private static void observe(Object server) {
        try {
            Set<?> ids;
            Set<?> players = null;
            Object events = null;
            Method version = null;
            Object connections = null;
            try {
                connections = server.getClass().getMethod("getConnectionSecrets").invoke(server);
            } catch (NoSuchMethodException legacy) {
                // Protocol 20 exposes only the player ID index.
            }
            if (connections == null) {
                ids = keys(server, "secrets");
            } else {
                ids = keys(connections, "byConnectionId");
                // 2.7 can also negotiate protocol 20 with a 2.6 client.
                try {
                    Class<?> plugin = Class.forName("de.maxhenkel.voicechat.Voicechat", false, server.getClass().getClassLoader());
                    events = plugin.getField("SERVER").get(null);
                    if (events != null) {
                        version = events.getClass().getMethod("getCompatibilityVersion", UUID.class);
                        players = keys(connections, "byPlayer");
                    }
                } catch (ReflectiveOperationException unavailable) {
                    System.err.println("[QuMine] Legacy voice compatibility information unavailable");
                }
            }
            Set<UUID> sent = new HashSet<>();
            long refresh = 0;
            while (server == current) {
                Set<UUID> next = new HashSet<>();
                for (Object id : ids) {
                    if (next.size() >= 1024) break;
                    next.add((UUID) id);
                }
                if (players != null) {
                    for (Object player : players) {
                        if (next.size() >= 1024) break;
                        if (Integer.valueOf(20).equals(version.invoke(events, player))) next.add((UUID) player);
                    }
                }
                long now = System.nanoTime();
                if (refresh == 0 || now - refresh >= 0 || !sent.equals(next)) {
                    StringBuilder line = new StringBuilder("voice ");
                    for (UUID id : next) line.append(id).append(' ');
                    synchronized (Voice.class) {
                        if (server != current) return;
                        if (Hooks.publish(line.append('\n').toString())) {
                            sent = next;
                            refresh = now + 3000000000L;
                        }
                    }
                }
                Thread.sleep(100);
            }
        } catch (Throwable ignored) {
            System.err.println("[QuMine] Unsupported Simple Voice Chat registration layout");
            stop(server);
        }
    }
}
