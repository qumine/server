package io.qumine.jndiguard;

import java.io.File;
import java.lang.instrument.ClassFileTransformer;
import java.lang.instrument.Instrumentation;
import java.net.URL;
import java.net.URLClassLoader;

/**
 * Log4Shell guard (CVE-2021-44228). It installs a class transformer that, in
 * any class loader, rewrites Log4j's JndiLookup.lookup to return null, so
 * ${jndi:...} in a log message resolves to nothing. It changes no files, so it
 * survives a bundler restoring an extracted library and a library downloaded
 * later, and leaves checksums and signatures intact.
 *
 * ASM is loaded in a private class loader whose parent is the platform loader,
 * so it never reaches the game's or a mod's class path. The guard fails closed:
 * it registers the transformer, retransforms any already-loaded match, then
 * proves the registered transformer disables a lookup in this JVM. If any of
 * that fails, premain throws and the server does not start.
 */
public final class Agent {
    public static void premain(String args, Instrumentation inst) {
        try {
            File dir = new File(Agent.class.getProtectionDomain().getCodeSource().getLocation().toURI()).getParentFile();
            URL[] urls = {jar(dir, "asm.jar"), jar(dir, "asm-tree.jar"), jar(dir, "guard.jar")};
            ClassLoader isolated = new URLClassLoader(urls, ClassFileTransformer.class.getClassLoader());

            Class<?> guardClass = Class.forName("io.qumine.jndiguard.Guard", true, isolated);
            ClassFileTransformer guard = (ClassFileTransformer) guardClass.getDeclaredConstructor().newInstance();
            inst.addTransformer(guard, true);

            // Fix any JndiLookup loaded before the agent, and refuse to start if
            // one is already loaded that cannot be modified.
            guardClass.getMethod("protectAlreadyLoaded", Instrumentation.class).invoke(null, inst);

            // Prove the REGISTERED transformer, by loading an untouched sample
            // through a fresh loader and checking both lookup overloads.
            Class.forName("io.qumine.jndiguard.SelfTest", true, isolated).getMethod("run").invoke(null);
            System.err.println("[QuMine] Log4Shell guard active");
        } catch (Throwable t) {
            throw new IllegalStateException("[QuMine] Log4Shell guard failed to install; refusing to start the server", t);
        }
    }

    private static URL jar(File dir, String name) throws Exception {
        return new File(dir, name).toURI().toURL();
    }
}
