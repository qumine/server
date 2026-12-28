package io.qumine.jndiguard;

import java.lang.instrument.ClassFileTransformer;
import java.lang.instrument.Instrumentation;
import java.security.ProtectionDomain;
import org.objectweb.asm.ClassReader;
import org.objectweb.asm.ClassWriter;
import org.objectweb.asm.Opcodes;
import org.objectweb.asm.tree.ClassNode;
import org.objectweb.asm.tree.InsnList;
import org.objectweb.asm.tree.InsnNode;
import org.objectweb.asm.tree.MethodNode;

/**
 * Replaces every JndiLookup.lookup(...)->String body with "return null". It
 * matches relocated copies by the class-name suffix. When a matching class
 * cannot be neutralized it stops the JVM: a thrown transformer is swallowed by
 * the instrumentation layer and would leave the original class active, so
 * failing closed means halting.
 */
public final class Guard implements ClassFileTransformer {
    static final String SUFFIX = "log4j/core/lookup/JndiLookup";

    /** How a matched-but-unprotected class ends the JVM. Replaceable in tests. */
    interface Stopper {
        void stop(String reason);
    }

    static Stopper stopper = reason -> {
        System.err.println("[QuMine] FATAL: " + reason + "; stopping the server");
        Runtime.getRuntime().halt(70);
    };

    @Override
    public byte[] transform(ClassLoader loader, String name, Class<?> beingRedefined,
            ProtectionDomain pd, byte[] classfile) {
        // Read the name from the bytecode, but fall back to the name the loader
        // gave so an unreadable yet matching class is not silently skipped.
        String cls = resolveName(classfile, name);
        if (cls == null || !cls.endsWith(SUFFIX)) {
            return null;
        }
        byte[] out;
        try {
            out = neutralize(classfile);
        } catch (Throwable unreadable) {
            stopper.stop("cannot rewrite recognized class " + cls + ": " + unreadable);
            return null; // unreachable in production (halt); a test stopper throws
        }
        if (out == null) {
            stopper.stop("recognized class " + cls + " has no lookup(...)->String method");
            return null;
        }
        return out;
    }

    static String resolveName(byte[] classfile, String loaderName) {
        try {
            return new ClassReader(classfile).getClassName();
        } catch (Throwable notReadable) {
            return loaderName;
        }
    }

    /**
     * Fixes any JndiLookup already loaded before the agent, and refuses to start
     * if one is present that cannot be modified (which the self-test, loading a
     * fresh sample, would not catch).
     */
    public static void protectAlreadyLoaded(Instrumentation inst) throws Exception {
        for (Class<?> c : inst.getAllLoadedClasses()) {
            String internal = c.getName().replace('.', '/');
            if (!internal.endsWith(SUFFIX)) {
                continue;
            }
            requireModifiable(internal, inst.isModifiableClass(c));
            inst.retransformClasses(c);
        }
    }

    static void requireModifiable(String internalName, boolean modifiable) {
        if (!modifiable) {
            throw new IllegalStateException("a Log4j JndiLookup class is already loaded and cannot be modified: " + internalName);
        }
    }

    /** Returns rewritten bytes, or null when there is no lookup method to change. */
    public static byte[] neutralize(byte[] classfile) {
        ClassReader cr = new ClassReader(classfile);
        ClassNode cn = new ClassNode();
        cr.accept(cn, 0);
        boolean changed = false;
        for (MethodNode mn : cn.methods) {
            if (mn.name.equals("lookup") && mn.desc.endsWith(")Ljava/lang/String;")
                    && (mn.access & Opcodes.ACC_ABSTRACT) == 0 && (mn.access & Opcodes.ACC_NATIVE) == 0) {
                InsnList body = new InsnList();
                body.add(new InsnNode(Opcodes.ACONST_NULL));
                body.add(new InsnNode(Opcodes.ARETURN));
                mn.instructions = body;
                if (mn.tryCatchBlocks != null) {
                    mn.tryCatchBlocks.clear();
                }
                mn.localVariables = null;
                mn.maxStack = 1;
                changed = true;
            }
        }
        if (!changed) {
            return null;
        }
        ClassWriter cw = new ClassWriter(ClassWriter.COMPUTE_MAXS);
        cn.accept(cw);
        return cw.toByteArray();
    }
}
