package io.qumine.probe;

import java.io.*;
import java.lang.reflect.Method;
import java.util.concurrent.ArrayBlockingQueue;
import java.util.concurrent.TimeUnit;

/** Loaded by the bootstrap loader so isolated mod loaders can also see it.
 * The game thread never waits for IO. A slow reader merely loses a sample. */
public final class Hooks {
    private static final ArrayBlockingQueue<String> samples = new ArrayBlockingQueue<>(1);
    private static long start, window, busy, ticks;
    private static Method names;
    private static boolean lookedUp;
    private static Object nameSource;
    private static final java.util.regex.Pattern PLAYER = java.util.regex.Pattern.compile("[.]?[a-zA-Z0-9_]{1,16}");

    public static void open() throws IOException {
        final OutputStream pipe = new FileOutputStream("/proc/self/fd/3");
        Thread writer = new Thread(() -> {
            try (OutputStream out = pipe) {
                while (true) out.write(samples.take().getBytes("US-ASCII"));
            } catch (IOException | InterruptedException ignored) {}
        }, "QuMine measurements");
        writer.setDaemon(true);
        writer.start();
    }

    static boolean publish(String line) {
        return samples.offer(line);
    }

    public static void begin() {
        start = System.nanoTime();
    }

    public static void end(Object server) {
        try {
            long now = System.nanoTime();
            if (window == 0) { window = now; return; }
            busy += now - start;
            ticks++;
            long span = now - window;
            if (span < TimeUnit.SECONDS.toNanos(5)) return;
            String sample = ticks + " " + span + " " + busy;
            window = now;
            busy = ticks = 0;
            samples.offer(sample + roster(server) + "\n");
        } catch (Throwable ignored) {
            // A missing measurement must never fail a game tick.
        }
    }

    private static String roster(Object server) {
        try {
            if (!lookedUp) {
                lookedUp = true;
                Class<?> type = server.getClass();
                if (type.getName().endsWith(".RegionizedServer")) {
                    type = Class.forName("net.minecraft.server.MinecraftServer", false, type.getClassLoader());
                    server = type.getMethod("getServer").invoke(null);
                }
                nameSource = server;
                while (type != null && !type.getName().endsWith(".MinecraftServer")) type = type.getSuperclass();
                if (type == null) return "";
                // The player-name accessor is the sole public String[] getter
                // even on obfuscated Java builds. Ambiguity means count only.
                Method candidate = null;
                for (Method m : type.getDeclaredMethods()) {
                    int flags = m.getModifiers();
                    if (java.lang.reflect.Modifier.isPublic(flags) && !java.lang.reflect.Modifier.isStatic(flags)
                            && m.getParameterCount() == 0 && m.getReturnType() == String[].class) {
                        if (candidate != null) return "";
                        candidate = m;
                    }
                }
                names = candidate;
            }
            if (names == null) return "";
            String[] players = (String[]) names.invoke(nameSource);
            if (players.length > 256) return "";
            StringBuilder result = new StringBuilder(" ").append(players.length);
            for (String player : players) {
                if (player == null || !PLAYER.matcher(player).matches()) return "";
                result.append(' ').append(player);
            }
            return result.toString();
        } catch (Throwable ignored) {
            return "";
        }
    }
}
