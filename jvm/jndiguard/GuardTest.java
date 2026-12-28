package io.qumine.jndiguard;

import org.objectweb.asm.ClassWriter;
import org.objectweb.asm.MethodVisitor;
import org.objectweb.asm.Opcodes;

/** Build-time checks for the guard. Exits non-zero (failing the image build) on any failure. */
public final class GuardTest {
    static final class Stopped extends RuntimeException {
        Stopped(String r) { super(r); }
    }

    public static void main(String[] args) {
        Guard.stopper = reason -> { throw new Stopped(reason); };
        int failed = 0;
        failed += check("readable match neutralized", readableMatchNeutralized());
        failed += check("unreadable-but-named match stops (correction 2)", unreadableNamedMatchStops());
        failed += check("match without lookup stops", matchWithoutLookupStops());
        failed += check("non-match is left alone", nonMatchLeftAlone());
        failed += check("already-loaded unmodifiable refuses (correction 1)", unmodifiableRefuses());
        failed += check("already-loaded modifiable is accepted", modifiableAccepted());
        if (failed > 0) {
            System.err.println("GuardTest: " + failed + " failure(s)");
            System.exit(1);
        }
        System.out.println("GuardTest: all checks passed");
    }

    static int check(String name, boolean ok) {
        System.out.println((ok ? "ok   " : "FAIL ") + name);
        return ok ? 0 : 1;
    }

    static final String MATCH = "shaded/org/apache/logging/log4j/core/lookup/JndiLookup";

    static boolean readableMatchNeutralized() {
        try {
            byte[] out = new Guard().transform(null, MATCH, null, null, sample(MATCH, true, true));
            if (out == null) return false;
            Object r = invokeLookup(out, MATCH);
            return r == null;
        } catch (Throwable t) { return false; }
    }

    static boolean unreadableNamedMatchStops() {
        try {
            new Guard().transform(null, MATCH, null, null, new byte[]{1, 2, 3, 4});
            return false; // should have stopped
        } catch (Stopped s) { return true; } catch (Throwable t) { return false; }
    }

    static boolean matchWithoutLookupStops() {
        try {
            new Guard().transform(null, MATCH, null, null, sample(MATCH, false, false));
            return false;
        } catch (Stopped s) { return true; } catch (Throwable t) { return false; }
    }

    static boolean nonMatchLeftAlone() {
        try {
            String other = "com/example/Harmless";
            return new Guard().transform(null, other, null, null, sample(other, true, false)) == null;
        } catch (Throwable t) { return false; }
    }

    static boolean unmodifiableRefuses() {
        try {
            Guard.requireModifiable(MATCH, false);
            return false; // should have thrown
        } catch (IllegalStateException e) { return true; } catch (Throwable t) { return false; }
    }

    static boolean modifiableAccepted() {
        try {
            Guard.requireModifiable(MATCH, true);
            return true;
        } catch (Throwable t) { return false; }
    }

    static Object invokeLookup(byte[] cf, String internal) throws Exception {
        Class<?> c = new Loader().define(internal.replace('/', '.'), cf);
        return c.getMethod("lookup", String.class).invoke(c.getDeclaredConstructor().newInstance(), "ldap://127.0.0.1:1/x");
    }

    static byte[] sample(String internal, boolean withString, boolean withObject) {
        ClassWriter cw = new ClassWriter(ClassWriter.COMPUTE_MAXS);
        cw.visit(Opcodes.V1_8, Opcodes.ACC_PUBLIC, internal, null, "java/lang/Object", null);
        MethodVisitor init = cw.visitMethod(Opcodes.ACC_PUBLIC, "<init>", "()V", null, null);
        init.visitCode();
        init.visitVarInsn(Opcodes.ALOAD, 0);
        init.visitMethodInsn(Opcodes.INVOKESPECIAL, "java/lang/Object", "<init>", "()V", false);
        init.visitInsn(Opcodes.RETURN);
        init.visitMaxs(0, 0);
        init.visitEnd();
        if (withString) marker(cw, "(Ljava/lang/String;)Ljava/lang/String;");
        if (withObject) marker(cw, "(Ljava/lang/Object;Ljava/lang/String;)Ljava/lang/String;");
        if (!withString && !withObject) {
            MethodVisitor mv = cw.visitMethod(Opcodes.ACC_PUBLIC, "unrelated", "()V", null, null);
            mv.visitCode();
            mv.visitInsn(Opcodes.RETURN);
            mv.visitMaxs(0, 0);
            mv.visitEnd();
        }
        cw.visitEnd();
        return cw.toByteArray();
    }

    static void marker(ClassWriter cw, String desc) {
        MethodVisitor mv = cw.visitMethod(Opcodes.ACC_PUBLIC, "lookup", desc, null, null);
        mv.visitCode();
        mv.visitLdcInsn("LIVE");
        mv.visitInsn(Opcodes.ARETURN);
        mv.visitMaxs(0, 0);
        mv.visitEnd();
    }

    static final class Loader extends ClassLoader {
        Loader() { super(GuardTest.class.getClassLoader()); }
        Class<?> define(String name, byte[] b) { return defineClass(name, b, 0, b.length); }
    }
}
