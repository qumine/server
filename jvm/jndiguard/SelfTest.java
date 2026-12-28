package io.qumine.jndiguard;

import java.lang.reflect.Method;
import org.objectweb.asm.ClassWriter;
import org.objectweb.asm.MethodVisitor;
import org.objectweb.asm.Opcodes;

/**
 * Proves the REGISTERED transformer, not just the neutralize helper: after the
 * agent installs the transformer, this loads an untouched sample whose name
 * ends with the guarded suffix through a fresh loader, so the transformer runs
 * on it exactly as it will on Log4j, and checks that both lookup overloads
 * return null. If the transformer is inactive or incomplete, the sample still
 * returns its live marker and premain aborts the server.
 */
public final class SelfTest {
    private static final String SAMPLE = "io/qumine/jndiguard/probe/log4j/core/lookup/JndiLookup";

    public static void run() throws Exception {
        Class<?> c = new Defining().define(SAMPLE.replace('/', '.'), sample());
        Object instance = c.getDeclaredConstructor().newInstance();
        Object one = c.getMethod("lookup", String.class).invoke(instance, "ldap://127.0.0.1:1/x");
        Object two = c.getMethod("lookup", Object.class, String.class).invoke(instance, null, "ldap://127.0.0.1:1/x");
        if (one != null || two != null) {
            throw new IllegalStateException("registered guard did not neutralize the sample: lookup(String)=" + one + " lookup(Object,String)=" + two);
        }
    }

    // Untouched sample: both lookup overloads return the live marker until the
    // transformer rewrites them.
    private static byte[] sample() {
        ClassWriter cw = new ClassWriter(ClassWriter.COMPUTE_MAXS);
        cw.visit(Opcodes.V1_8, Opcodes.ACC_PUBLIC, SAMPLE, null, "java/lang/Object", null);
        MethodVisitor init = cw.visitMethod(Opcodes.ACC_PUBLIC, "<init>", "()V", null, null);
        init.visitCode();
        init.visitVarInsn(Opcodes.ALOAD, 0);
        init.visitMethodInsn(Opcodes.INVOKESPECIAL, "java/lang/Object", "<init>", "()V", false);
        init.visitInsn(Opcodes.RETURN);
        init.visitMaxs(0, 0);
        init.visitEnd();
        marker(cw, "(Ljava/lang/String;)Ljava/lang/String;");
        marker(cw, "(Ljava/lang/Object;Ljava/lang/String;)Ljava/lang/String;");
        cw.visitEnd();
        return cw.toByteArray();
    }

    private static void marker(ClassWriter cw, String desc) {
        MethodVisitor mv = cw.visitMethod(Opcodes.ACC_PUBLIC, "lookup", desc, null, null);
        mv.visitCode();
        mv.visitLdcInsn("LIVE");
        mv.visitInsn(Opcodes.ARETURN);
        mv.visitMaxs(0, 0);
        mv.visitEnd();
    }

    private static final class Defining extends ClassLoader {
        Defining() {
            super(SelfTest.class.getClassLoader());
        }

        Class<?> define(String name, byte[] b) {
            return defineClass(name, b, 0, b.length);
        }
    }
}
