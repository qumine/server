package io.qumine.probe;

import java.lang.instrument.ClassFileTransformer;
import java.security.ProtectionDomain;
import org.objectweb.asm.*;
import static org.objectweb.asm.Opcodes.*;

/** Only wrap the outer server tick. Never count a world, player or child tick. */
public final class Transform implements ClassFileTransformer {
    private static final String HOOKS = "io/qumine/probe/Hooks";
    private final boolean global;
    private final boolean voice;
    public Transform(boolean global, boolean voice) { this.global = global; this.voice = voice; }
    @Override public byte[] transform(ClassLoader loader, String name, Class<?> type, ProtectionDomain domain, byte[] bytes) {
        if (name == null) return null;
        if (voice && name.equals("de/maxhenkel/voicechat/voice/server/Server")) return voiceServer(bytes);
        if (global) {
            if (!name.equals("io/papermc/paper/threadedregions/RegionizedServer")) return null;
        } else if (!name.startsWith("net/minecraft/server/") || !name.endsWith("/MinecraftServer")) return null;
        ClassReader reader = new ClassReader(bytes);
        FindTick tick = new FindTick();
        if (global) tick.method = "globalTick(J)V"; // Never add together concurrently ticking regions.
        else reader.accept(tick, ClassReader.SKIP_DEBUG | ClassReader.SKIP_FRAMES);
        if (tick.method == null || tick.ambiguous) return null;
        ClassWriter output = new ClassWriter(reader, ClassWriter.COMPUTE_MAXS);
        reader.accept(new ClassVisitor(ASM9, output) {
            @Override public MethodVisitor visitMethod(int access, String method, String desc, String sig, String[] exceptions) {
                MethodVisitor next = super.visitMethod(access, method, desc, sig, exceptions);
                if (!tick.method.equals(method + desc)) return next;
                return new MethodVisitor(ASM9, next) {
                    @Override public void visitCode() {
                        super.visitCode();
                        super.visitMethodInsn(INVOKESTATIC, HOOKS, "begin", "()V", false);
                    }
                    @Override public void visitInsn(int opcode) {
                        if (opcode == RETURN) {
                            super.visitVarInsn(ALOAD, 0);
                            super.visitMethodInsn(INVOKESTATIC, HOOKS, "end", "(Ljava/lang/Object;)V", false);
                        }
                        super.visitInsn(opcode);
                    }
                };
            }
        }, 0);
        return output.toByteArray();
    }

    // Observe an initialized instance only. Never change voice packet code.
    private byte[] voiceServer(byte[] bytes) {
        ClassReader reader = new ClassReader(bytes);
        ClassWriter output = new ClassWriter(reader, ClassWriter.COMPUTE_MAXS);
        reader.accept(new ClassVisitor(ASM9, output) {
            @Override public MethodVisitor visitMethod(int access, String method, String desc, String sig, String[] exceptions) {
                MethodVisitor next = super.visitMethod(access, method, desc, sig, exceptions);
                boolean init = method.equals("<init>");
                if (!init && !(method.equals("close") && desc.equals("()V") && (access & ACC_STATIC) == 0)) return next;
                return new MethodVisitor(ASM9, next) {
                    @Override public void visitInsn(int opcode) {
                        if (opcode == RETURN) {
                            super.visitVarInsn(ALOAD, 0);
                            super.visitMethodInsn(INVOKESTATIC, "io/qumine/probe/Voice", init ? "start" : "stop", "(Ljava/lang/Object;)V", false);
                        }
                        super.visitInsn(opcode);
                    }
                };
            }
        }, 0);
        return output.toByteArray();
    }

    // Before the unobfuscated releases, identify the tick by its own profiler
    // sections. The inner tickChildren also takes a BooleanSupplier.
    private static final class FindTick extends ClassVisitor {
        String method;
        boolean ambiguous;
        FindTick() { super(ASM9); }
        @Override public MethodVisitor visitMethod(int access, String name, String desc, String sig, String[] exceptions) {
            if ((access & (ACC_STATIC | ACC_ABSTRACT)) != 0 ||
                !(desc.equals("(Ljava/util/function/BooleanSupplier;)V") || desc.equals("()V"))) return null;
            return new MethodVisitor(ASM9) {
                boolean save, tally;
                @Override public void visitLdcInsn(Object value) {
                    if ("save".equals(value) || "autosave".equals(value)) save = true;
                    if ("tallying".equals(value) || "tally".equals(value)) tally = true;
                }
                @Override public void visitEnd() {
                    if (name.equals("tickServer") || name.equals("method_3748") || name.equals("func_71217_p") || (tally && (save || desc.contains("BooleanSupplier")))) {
                        ambiguous = method != null;
                        method = name + desc;
                    }
                }
            };
        }
    }
}
