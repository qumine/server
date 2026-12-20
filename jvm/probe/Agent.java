package io.qumine.probe;

import java.io.File;
import java.lang.instrument.ClassFileTransformer;
import java.lang.instrument.Instrumentation;
import java.net.URL;
import java.net.URLClassLoader;

/** No dependency on a game API. Keep ASM out of the server's class path. */
public final class Agent {
    public static void premain(String args, Instrumentation inst) {
        try {
            File dir = new File(Agent.class.getProtectionDomain().getCodeSource().getLocation().toURI()).getParentFile();
            URL[] urls = {new File(dir, "asm.jar").toURI().toURL(), new File(dir, "transform.jar").toURI().toURL()};
            ClassLoader loader = new URLClassLoader(urls, ClassFileTransformer.class.getClassLoader());
            ClassFileTransformer transformer = (ClassFileTransformer) Class.forName(
                "io.qumine.probe.Transform", true, loader).getConstructor(boolean.class, boolean.class)
                .newInstance(args != null && args.startsWith("global"), args != null && args.endsWith("voice"));
            Hooks.open();
            inst.addTransformer(transformer);
        } catch (Throwable ignored) {
            System.err.println("[QuMine] Tick measurements unavailable");
        }
    }
}
