# Executed inside the managed container. Uses one selected GPU and 4 bytes.
import ctypes as C
d=C.CDLL('libcuda.so.1')
def call(name,*args):
    rc=getattr(d,name)(*args)
    if rc: raise RuntimeError(f'{name}: CUDA error {rc}')
call('cuInit',0)
count=C.c_int(); call('cuDeviceGetCount',C.byref(count)); assert count.value==1,count.value
dev=C.c_int(); call('cuDeviceGet',C.byref(dev),0)
ctx=C.c_void_p(); call('cuCtxCreate_v2',C.byref(ctx),0,dev)
ptr=C.c_uint64(); module=C.c_void_p()
try:
    ptx=b'''.version 7.0
.target sm_70
.address_size 64
.visible .entry write_answer(.param .u64 output) {
.reg .b64 %rd;
.reg .b32 %r;
ld.param.u64 %rd, [output];
mov.u32 %r, 42;
st.global.u32 [%rd], %r;
ret;
}
'''
    call('cuModuleLoadData',C.byref(module),C.c_char_p(ptx))
    func=C.c_void_p(); call('cuModuleGetFunction',C.byref(func),module,b'write_answer')
    call('cuMemAlloc_v2',C.byref(ptr),C.c_size_t(4))
    args=(C.c_void_p*1)(C.cast(C.byref(ptr),C.c_void_p))
    call('cuLaunchKernel',func,1,1,1,1,1,1,0,C.c_void_p(),args,C.c_void_p())
    call('cuCtxSynchronize')
    result=C.c_uint32(); call('cuMemcpyDtoH_v2',C.byref(result),ptr,C.c_size_t(4))
    assert result.value==42,result.value
    print('CUDA_KERNEL=PASS visible_devices=1 allocation_bytes=4 output=42')
finally:
    if ptr.value: call('cuMemFree_v2',ptr)
    if module.value: call('cuModuleUnload',module)
    call('cuCtxDestroy_v2',ctx)
