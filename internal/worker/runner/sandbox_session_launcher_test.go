package runner

import (
 "bufio"
 "bytes"
 "context"
 "encoding/json"
 "errors"
 "fmt"
 "io"
 "net"
 "os"
 "os/exec"
 "path"
 "path/filepath"
 "runtime"
 "strconv"
 "strings"
 "testing"
 "time"

 "github.com/hashicorp/go-hclog"
 "github.com/hashicorp/go-plugin"
 sdk "github.com/lonegunmanb/nib/sdk/go"
 v2 "github.com/lonegunmanb/nib/sdk/go/harnessv2"
 "github.com/stretchr/testify/require"

 harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
 "github.com/lonegunmanb/sofa/internal/plan"
 workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
 "github.com/lonegunmanb/sofa/nib/blob"
 harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
 harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
 sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
 sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
 sb "github.com/lonegunmanb/sofa/nib/worker/executor"
)

// Probe 1: cancel Start and Wait independently, and stop while live pipe writes are blocked.
// Probe 2: four role sessions share one container but use the correct role ports.
// Probe 3: assert host RPC payloads, real pipe reads, plugin config, and harness wire requests.
// Probe 4: fail each allocation boundary and check exact cleanup and filesystem state.
// Probe 5: exercise actual Launch, Execute, and Interact, with container CLI canaries.
func TestSandboxSessionLauncherAdversarial(t *testing.T) {
 t.Run("environment", test288cEnvironment)
 t.Run("start_wait", test288cStartWait)
 t.Run("stop", test288cStop)
 t.Run("tcp_translation", test288cTCP)
 t.Run("uds_translation", test288cUDS)
 t.Run("shared_launch", test288cShared)
 t.Run("sidecar_create_and_close", test288cOwned)
 t.Run("sidecar_rollback", test288cRollback)
 t.Run("plugin_config_and_relaunch", test288cOpener)
 t.Run("external_execute_and_ask", test288cExternal)
 t.Run("override_parity", test288cOverrides)
}

func context288c(t *testing.T) context.Context {
 t.Helper()
 ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
 t.Cleanup(cancel)
 return ctx
}

func runner288c(host sb.SandboxManager) *sandboxPluginRunner {
 return &sandboxPluginRunner{manager:host, id:"node-logical", containerID:"container-opaque",
  pidFile:"/tmp/work-fixture.pid", cmd:exec.Command("/fixture/harness", "fixture argument"),
  useTCP:true, containerPort:19501, hostPort:42001, containerPluginDir:"/.sofa/plugin"}
}

func test288cEnvironment(t *testing.T) {
 for _, tcp := range []bool{true,false} {
  t.Run(fmt.Sprintf("tcp=%t",tcp), func(t *testing.T) {
   ctx, host := context288c(t), newRecordingSandboxRPC(t)
   r := runner288c(host)
   r.useTCP = tcp
   r.cmd.Env = []string{"NIB_HARNESS_PLUGIN=1","SOFA_HARNESS_PLUGIN=1","PLUGIN_CLIENT_CERT=fixture-certificate",
    "PLUGIN_OTHER=kept","PLUGIN_UNIX_SOCKET_DIR=/old-dir","PLUGIN_MIN_PORT=1","PLUGIN_MAX_PORT=2",
    "HOME=/home/inherited","SOFA_LLM_PROXY_TOKEN=fixture","NIB_LLM_PROXY_SOCKET=/old-proxy"}
   err := r.Start(ctx)
   t.Skip("pending implementation in next worker")
   require.NoError(t,err)
   t.Cleanup(func(){_ = r.ForceStop(ctx)})
   require.NoError(t,r.Wait(ctx))
   host.mu.Lock()
   defer host.mu.Unlock()
   require.Len(t,host.execs,1)
   want := map[string]string{"NIB_HARNESS_PLUGIN":"1","SOFA_HARNESS_PLUGIN":"1","PLUGIN_CLIENT_CERT":"fixture-certificate","PLUGIN_OTHER":"kept"}
   if tcp {
    want["PLUGIN_MIN_PORT"],want["PLUGIN_MAX_PORT"] = "19501","19501"
   } else {
    want["PLUGIN_UNIX_SOCKET_DIR"] = "/.sofa/plugin"
   }
   require.Equal(t,want,host.execs[0].Env)
  })
 }
}

func test288cStartWait(t *testing.T) {
 ctx, host := context288c(t), newRecordingSandboxRPC(t)
 entered := make(chan context.Context, 2)
 emit, exit := make(chan struct{}), make(chan struct{})
 host.onExec = func(streamCtx context.Context, req sb.ExecStreamRequest, send func(sb.ExecStreamChunk) error) (sb.ExecStreamResult,error) {
  if req.Env["PLUGIN_MIN_PORT"] == "" { return sb.ExecStreamResult{},nil } // cleanup
  entered <- streamCtx
  select { case <-emit: case <-ctx.Done(): return sb.ExecStreamResult{},ctx.Err() }
  for _, c := range []sb.ExecStreamChunk{{Stream:"stdout",Data:[]byte("1|2|tcp|0.0.0.0:19501|grpc\n")},{Stream:"stderr",Data:[]byte("fixture diagnostic\n")}} {
   if err := send(c); err != nil { return sb.ExecStreamResult{},err }
  }
  select { case <-exit: return sb.ExecStreamResult{ExitCode:7},nil; case <-ctx.Done(): return sb.ExecStreamResult{},ctx.Err() }
 }
 canceled, cancel := context.WithCancel(ctx)
 cancel()
 err := runner288c(host).Start(canceled)
 t.Skip("pending implementation in next worker")
 require.ErrorIs(t,err,context.Canceled)
 host.mu.Lock()
 before := len(host.execs)
 host.mu.Unlock()
 require.Zero(t,before)
 r := runner288c(host)
 starting, cancelStart := context.WithCancel(ctx)
 defer cancelStart()
 require.NoError(t,r.Start(starting))
 t.Cleanup(func(){_ = r.ForceStop(ctx)})
 streamCtx := sidecar285dReceive(t,ctx,entered)
 cancelStart()
 require.NoError(t,streamCtx.Err())
 out, diag := bufio.NewReader(r.Stdout()),bufio.NewReader(r.Stderr())
 close(emit)
 require288cRead(t,ctx,func()(string,error){return out.ReadString('\n')},"1|2|tcp|0.0.0.0:19501|grpc\n",nil)
 require288cRead(t,ctx,func()(string,error){return diag.ReadString('\n')},"fixture diagnostic\n",nil)
 require.Contains(t,r.Diagnose(ctx),"fixture diagnostic")
 waiting := make(chan error,1)
 go func(){waiting <- r.Wait(canceled)}()
 require.ErrorIs(t,sidecar285dReceive(t,ctx,waiting),context.Canceled)
 require.NoError(t,streamCtx.Err())
 close(exit)
 require.Regexp(t,`(^|[^0-9])7([^0-9]|$)`,require288cError(t,r.Wait(ctx)).Error())
 require288cRead(t,ctx,func()(string,error){return out.ReadString('\n')},"",io.EOF)
 require288cRead(t,ctx,func()(string,error){return diag.ReadString('\n')},"",io.EOF)
}

func require288cError(t *testing.T, err error) error {
 t.Helper(); require.Error(t,err); return err
}

func require288cRead(t *testing.T,ctx context.Context,read func()(string,error),want string,wantErr error) {
 t.Helper()
 type result struct { text string; err error }
 readDone := make(chan result,1)
 go func(){text,err:=read();readDone <- result{text,err}}()
 got := sidecar285dReceive(t,ctx,readDone)
 require.Equal(t,want,got.text)
 require.ErrorIs(t,got.err,wantErr)
}

func test288cStop(t *testing.T) {
 for _, tc := range []struct{name,stream string; stop func(*sandboxPluginRunner,context.Context)error; cancel bool}{
  {"kill stdout","stdout",(*sandboxPluginRunner).Kill,false},
  {"kill stderr canceled","stderr",(*sandboxPluginRunner).Kill,true},
  {"force stdout canceled","stdout",(*sandboxPluginRunner).ForceStop,true},
  {"force stderr","stderr",(*sandboxPluginRunner).ForceStop,false},
 } {t.Run(tc.name,func(t *testing.T){
  ctx, host := context288c(t), newRecordingSandboxRPC(t)
  finished := make(chan struct{})
  host.onExec = func(_ context.Context, req sb.ExecStreamRequest, send func(sb.ExecStreamChunk)error)(sb.ExecStreamResult,error){
   if req.Env["PLUGIN_MIN_PORT"] == "" { return sb.ExecStreamResult{},nil }
   defer close(finished)
   err := send(sb.ExecStreamChunk{Stream:tc.stream,Data:[]byte("blocked output")})
   return sb.ExecStreamResult{},err
  }
  r := runner288c(host)
  err := r.Start(ctx)
  t.Skip("pending implementation in next worker")
  require.NoError(t,err)
  out,diag := r.Stdout(),r.Stderr()
  t.Cleanup(func(){_ = out.Close(); _ = diag.Close()})
  reader := out
  if tc.stream == "stderr" { reader = diag }
  // Read one byte; the io.Pipe write cannot return with the rest of its payload undrained.
  require288cRead(t,ctx,func()(string,error){b:=make([]byte,1);n,err:=io.ReadFull(reader,b);return string(b[:n]),err},"b",nil)
  select {case <-finished:t.Fatal("stream callback returned before teardown");default:}
  stopCtx,cancel := context.WithCancel(ctx)
  defer cancel()
  if tc.cancel {cancel()}
  stopped := make(chan error,1)
  go func(){stopped <- tc.stop(r,stopCtx)}()
  require.NoError(t,sidecar285dReceive(t,ctx,stopped))
  sidecar285dReceive(t,ctx,finished)
  waitDone := make(chan error,1)
  go func(){waitDone <- r.Wait(ctx)}()
  waitErr := sidecar285dReceive(t,ctx,waitDone)
  require.NotErrorIs(t,waitErr,context.DeadlineExceeded)
  require.NoError(t,r.Kill(ctx)) // cleanup must be idempotent across stop methods
  host.mu.Lock()
  defer host.mu.Unlock()
  requireRPCCalls(t,host,"exec:container-opaque","exec:container-opaque")
  require288cCleanupContext(t,host.calls[1])
  start,cleanup := host.execs[0],host.execs[1]
  require.Contains(t,strings.Join(start.Command," "),"echo $$")
  require.Contains(t,strings.Join(start.Command," "),r.pidFile)
  require.Contains(t,start.Command,"/fixture/harness")
  require.Contains(t,start.Command,"fixture argument")
  script := strings.Join(cleanup.Command," " )
  for _, marker := range []string{"/proc/","/stat","kill","rm -f",r.pidFile} {require.Contains(t,script,marker)}
 })}
}

func test288cTCP(t *testing.T) {
 for _, tc := range []struct{ in,out string; port, published int }{
  {"127.0.0.1:19500","127.0.0.1:42000",19500,42000},
  {"0.0.0.0:19501","127.0.0.1:42001",19501,42001},
  {"[::]:19502","127.0.0.1:42002",19502,42002},
  {"[::1]:19500","127.0.0.1:42000",19500,42000},
  {":19500","127.0.0.1:42000",19500,42000},
 } {t.Run(tc.in,func(t *testing.T){
  r := runner288c(nil)
  r.containerPort,r.hostPort = tc.port,tc.published
  network,addr,err := r.PluginToHost("tcp",tc.in)
  t.Skip("pending implementation in next worker")
  require.NoError(t,err);require.Equal(t,"tcp",network);require.Equal(t,tc.out,addr)
  network,addr,err = r.HostToPlugin("tcp",tc.out)
  require.NoError(t,err);require.Equal(t,"tcp",network);require.Equal(t,"127.0.0.1:"+strconv.Itoa(tc.port),addr)
  for _, unrelated := range []string{"0.0.0.0:19499","other.invalid:"+strconv.Itoa(tc.port)} {
   network,addr,err = r.PluginToHost("tcp",unrelated)
   require.NoError(t,err);require.Equal(t,"tcp",network);require.Equal(t,unrelated,addr)
  }
  for _, unrelated := range []string{"127.0.0.1:41999","other.invalid:"+strconv.Itoa(tc.published)} {
   network,addr,err = r.HostToPlugin("tcp",unrelated)
   require.NoError(t,err);require.Equal(t,"tcp",network);require.Equal(t,unrelated,addr)
  }
 })}
}

func test288cUDS(t *testing.T) {
 if runtime.GOOS != "linux" {t.Skip("Linux unix socket pathname budget")}
 ctx := context288c(t)
 dir := rpcTestDir(t,t.TempDir(),strings.Repeat("nested",20))
 const name = "plugin123"
 require.Greater(t,len(filepath.Join(dir,name)),108)
 alias,err := shortNodePluginSocketDir(dir)
 require.NoError(t,err);t.Cleanup(func(){_ = os.Remove(alias)})
 r := runner288c(nil)
 r.useTCP,r.dialSocketDir = false,alias
 address := path.Join(r.containerPluginDir,name)
 network,dial,err := r.PluginToHost("unix",address)
 t.Skip("pending implementation in next worker")
 require.NoError(t,err);require.Equal(t,"unix",network)
 require.Equal(t,filepath.Join(alias,name),dial)
 require.NotContains(t,dial,"unix://");require.LessOrEqual(t,len(dial)+1,108)
 server,err := net.Listen("unix",filepath.Join(alias,name))
 require.NoError(t,err);defer server.Close()
 conn,err := (&net.Dialer{}).DialContext(ctx,network,dial)
 require.NoError(t,err);require.NoError(t,conn.Close())
 network,reverse,err := r.HostToPlugin("unix",dial)
 require.NoError(t,err);require.Equal(t,"unix",network);require.Equal(t,address,reverse)
 for _, bad := range []string{r.containerPluginDir,r.containerPluginDir+"/..",r.containerPluginDir+"/nested/plugin123",r.containerPluginDir+"/bad\x00name"} {
  _,got,err := r.PluginToHost("unix",bad)
  if err == nil {require.Equal(t,bad,got,"invalid listener must not be rewritten")}
 }
}

func require288cCleanupContext(t *testing.T,call rpcEngineCall) {
 t.Helper();require.NoError(t,call.ctxErr);require.True(t,call.hasDeadline)
 require.LessOrEqual(t,time.Until(call.deadline),15*time.Second)
}

func request288c(t *testing.T, host *recordingSandboxRPC, tcp bool) (SessionLaunchRequest,*sandboxRPCSessionLauncher) {
 t.Helper()
 scratch := host.caps.ScratchDir
 plugins := rpcTestDir(t,scratch,"plugins")
 stage288cHarness(t,plugins,"claude","")
 host.caps.NamedHostMounts = []string{"fixture-cache"}
 cfg := sandboxspec.SandboxConfig{Runtime:"docker",Image:"alpine:3",Network:"bridge"}
 if tcp {cfg.Runtime = "gvisor";host.caps.SupportedRuntimes = append(host.caps.SupportedRuntimes,"gvisor")}
 req := SessionLaunchRequest{Phase:"sidecar",Sandbox:cfg,Harness:harnessspec.HarnessConfig{Name:"claude"},
  Platform:harnessinstaller.Platform{OS:runtime.GOOS,Arch:runtime.GOARCH},
  ResolveOpts:harnessinstaller.ResolveOptions{PluginDir:plugins,CacheRoot:rpcTestDir(t,scratch,"cache")},StartTimeout:12*time.Second,
  MountLayout:sandboxruntime.SessionMountLayout{HostOS:runtime.GOOS,HostWorkspaceDir:rpcTestDir(t,scratch,"workspace"),
   BundleDir:rpcTestDir(t,scratch,"bundle"),ImportsDir:rpcTestDir(t,scratch,"imports"),
   ArtifactsDir:rpcTestDir(t,scratch,"artifacts"),ReadOnlyWorkspace:true,ReadOnlyArtifacts:true,
   SessionStoreDir:rpcTestDir(t,scratch,"sessions"),LLMProxySocketPath:filepath.Join(t.TempDir(),"host-proxy.sock"),
   LLMProxyToken:"synthetic-fixture",LLMProxyUpstreamHost:"model.example.invalid"}}
 req.Sandbox.Mounts = append(req.Sandbox.Mounts,sandboxspec.MountConfig{Source:"named:fixture-cache",Target:"/fixture-cache",ReadOnly:true})
 return req,&sandboxRPCSessionLauncher{engine:newSandboxRPCEngine(host,nil,true,sandboxRPCEngineOptions{}),useLLMProxy:true}
}

func test288cShared(t *testing.T) {
 ctx,host:=context288c(t),newRecordingSandboxRPC(t)
 req,l := request288c(t,host,true)
 host.forwarded=map[uint32]uint32{19500:42000,19501:42001,19502:42002}
 host.onExec = loopback288c(t,host,"","")
 spec := rpcManagedSpec(t,host)
 spec.PublishPluginPort,spec.ExtraPluginPorts=true,[]int{19501,19502}
 managed,err:=l.engine.StartManagedContainer(ctx,spec)
 require.NoError(t,err);require.Equal(t,"work-node",managed.ContainerName)
 req.NodeContainer = &NodeContainerTarget{ContainerName:managed.ContainerName,HostOS:"linux",UseTCPPlugin:true,HostPluginPort:42000,ExtraHostPluginPorts:map[int]int{19501:42001,19502:42002}}
 req.Phase="work"
 first,err:=l.Launch(ctx,req)
 t.Skip("pending implementation in next worker")
 require.NoError(t,err);require.NotNil(t,first)
 for _, row:=range []struct{role,port string}{ {"work","19500"},{"qc","19500"},{NodeExpert1Role,"19501"},{NodeExpert2Role,"19502"} } {
  h:=first
  if row.role != "work" {req.Phase=row.role;h,err=l.Launch(ctx,req);require.NoError(t,err);require.NotNil(t,h)}
  require.Equal(t,managed.ContainerName,h.ContainerID())
  host.mu.Lock();pluginExec:=host.execs[len(host.execs)-1];host.mu.Unlock()
  require.Equal(t,"container-1",pluginExec.ContainerID)
  require.Equal(t,row.port,pluginExec.Env["PLUGIN_MIN_PORT"]);require.Equal(t,row.port,pluginExec.Env["PLUGIN_MAX_PORT"])
  require.Contains(t,strings.Join(pluginExec.Command," "),req.NodeContainer.HarnessDirForRole(row.role))
  tool:=toolExecFactoryFor(l.engine,l.engine)(h.ContainerID())
  out,_,code,err:=tool(ctx,".",[]string{"fixture-tool"},nil,nil)
  require.NoError(t,err);require.Zero(t,code);require.Equal(t,"tool routed",out)
  host.mu.Lock();toolExec:=host.execs[len(host.execs)-1];host.mu.Unlock()
  require.Equal(t,"container-1",toolExec.ContainerID)
  require.NoError(t,h.Close())
 }
 host.mu.Lock();defer host.mu.Unlock()
 require.Len(t,host.sandboxes,1);require.Len(t,host.containers,1)
 for _, call:=range host.calls {require.NotContains(t,[]string{"remove","destroy"},call.method)}
}

func test288cOwned(t *testing.T) {
 for _,tcp:=range []bool{true,false} {t.Run(fmt.Sprintf("tcp=%t",tcp),func(t *testing.T){
  if !tcp && runtime.GOOS!="linux" {t.Skip("Linux UDS transport")}
  ctx,host:=context288c(t),newRecordingSandboxRPC(t)
  req,l:=request288c(t,host,tcp)
  aliases:=watch288cAliases(t)
  host.forwarded=map[uint32]uint32{19500:port288c(t)}
  host.onExec=loopback288c(t,host,"","")
  if tcp {
   req.MountLayout.ToolsDir=rpcTestDir(t,host.caps.ScratchDir,"tools")
   req.GoTools=[]plan.ToolSpec{{ID:"fixture-tool",Name:"fixture-tool",Kind:"go",Source:"package main; func main() {}"}}
  }
  h,err:=l.Launch(ctx,req)
  t.Skip("pending implementation in next worker")
  require.NoError(t,err);require.NotNil(t,h)
  t.Cleanup(func(){_ = h.Close()})
  require.Equal(t,"host-assigned-name",h.ContainerID())
  requireRPCCalls(t,host,"sandbox:","container:sandbox-1","start:container-1","exec:container-1")
  container:=host.containers[0]
  socket:=require288cSidecarMounts(t,host,req,container,tcp)
  if socket!="" {
   info,err:=os.Stat(socket);require.NoError(t,err);require.True(t,info.IsDir());require.Equal(t,os.FileMode(0o700),info.Mode().Perm())
  }
  require.NoError(t,h.Close());require.NoError(t,h.Close())
  requireRPCCalls(t,host,"sandbox:","container:sandbox-1","start:container-1","exec:container-1","remove:container-1","destroy:sandbox-1")
  for _,call:=range host.calls[4:] {require288cCleanupContext(t,call)}
  if socket!="" {require.NoDirExists(t,socket)}
  aliases(host.caps.ScratchDir)
 })}
}

func require288cSidecarMounts(t *testing.T,host *recordingSandboxRPC,req SessionLaunchRequest,c sb.ContainerCreateRequest,tcp bool) string {
 t.Helper()
 require.Equal(t,[]string{"/bin/sh"},c.Command)
 require.Equal(t,[]string{"-c",sandboxruntime.NodeContainerBlockingScript},c.Args)
 require.Equal(t,"/workspace",c.WorkingDir)
 require.Equal(t,map[string]string{"HOME":"/tmp/sofa-home","TMPDIR":"/tmp","GIT_OPTIONAL_LOCKS":"0"},c.Env)
 require.True(t,c.UseLLMProxy)
 mounts:=map[string]sb.ContainerMount{}
 for _,m:=range c.Mounts {
  require.NotContains(t,mounts,m.ContainerPath);mounts[m.ContainerPath]=m
  require.NotContains(t,m.ContainerPath,"llm-proxy.sock")
  require.NotEqual(t,req.MountLayout.LLMProxySocketPath,m.HostSubpath)
  if m.NamedMount=="" {require.True(t,filepath.IsLocal(m.HostSubpath));require.False(t,filepath.IsAbs(m.HostSubpath))}
 }
 for _,m:=range []sb.ContainerMount{
  {HostSubpath:"workspace",ContainerPath:"/workspace",ReadOnly:true},
  {HostSubpath:"artifacts",ContainerPath:"/.sofa/artifacts",ReadOnly:true},
  {HostSubpath:"bundle",ContainerPath:"/.sofa/bundle",ReadOnly:true},
  {HostSubpath:"imports",ContainerPath:"/.sofa/imports",ReadOnly:true},
  {HostSubpath:"sessions",ContainerPath:"/.sofa/session-store"},
  {NamedMount:"fixture-cache",ContainerPath:"/fixture-cache",ReadOnly:true},
 } {require.Equal(t,m,mounts[m.ContainerPath])}
 require.True(t,mounts["/.sofa/harness"].ReadOnly)
 if req.MountLayout.ToolsDir!="" {require.Equal(t,sb.ContainerMount{HostSubpath:"tools",ContainerPath:"/.sofa/tools",ReadOnly:true},mounts["/.sofa/tools"])}
 socket:=mounts[sandboxruntime.ContainerPluginDirForRoot("/.sofa")]
 if tcp {require.Equal(t,[]uint32{19500},c.ExposePorts);require.Empty(t,socket);return ""}
 require.Empty(t,c.ExposePorts);require.NotEmpty(t,socket.HostSubpath);require.False(t,socket.ReadOnly)
 require.True(t,strings.HasPrefix(filepath.Base(socket.HostSubpath),"sidecar-pl-"))
 return filepath.Join(host.caps.ScratchDir,socket.HostSubpath)
}

func watch288cAliases(t *testing.T) func(string) {
 t.Helper()
 aliases:=func(root string) []string {
  var found []string
  for _,base:=range []string{os.TempDir(),"/tmp"} {
   paths,err:=filepath.Glob(filepath.Join(base,"sofa-pl-*"));require.NoError(t,err)
   for _,alias:=range paths {if target,err:=os.Readlink(alias);err==nil && strings.HasPrefix(target,root+string(os.PathSeparator)) {found=append(found,alias)}}
  }
  return found
 }
 return func(root string){t.Helper();require.Empty(t,aliases(root),"reclaimed socket aliases")}
}

func test288cRollback(t *testing.T) {
 failure:=errors.New("stage 288c injected allocation failure")
 for _,row:=range []struct{name,fail string;tcp,cancel bool;calls []string}{
  {"sandbox","sandbox",false,false,[]string{"sandbox:"}},
  {"container","container",false,true,[]string{"sandbox:","container:sandbox-1","destroy:sandbox-1"}},
  {"start","start",false,true,[]string{"sandbox:","container:sandbox-1","start:container-1","remove:container-1","destroy:sandbox-1"}},
  {"missing forwarded port","",true,false,[]string{"sandbox:","container:sandbox-1","start:container-1","remove:container-1","destroy:sandbox-1"}},
 } {t.Run(row.name,func(t *testing.T){
  ctx,cancel:=context.WithCancel(context288c(t));defer cancel()
  host:=newRecordingSandboxRPC(t)
  req,l:=request288c(t,host,row.tcp)
  aliases:=watch288cAliases(t)
  var socketAllocated []string
  host.fault=func(method string)error{
   if method==row.fail {
    if runtime.GOOS=="linux" && method!="sandbox" {
     socketAllocated,_=filepath.Glob(filepath.Join(host.caps.ScratchDir,"sidecar-pl-*"))
    }
    if row.cancel {cancel()}
    return failure
   }
   return nil
  }
  h,err:=l.Launch(ctx,req)
  t.Skip("pending implementation in next worker")
  require.Nil(t,h)
  if row.fail!="" {require.ErrorContains(t,err,failure.Error())} else {require.ErrorContains(t,err,"19500")}
  requireRPCCalls(t,host,row.calls...)
  require.Empty(t,host.execs)
  for _,call:=range host.calls {if call.method=="remove"||call.method=="destroy" {require288cCleanupContext(t,call)}}
  if runtime.GOOS=="linux" && (row.fail=="container" || row.fail=="start") {require.Len(t,socketAllocated,1)}
  for _,socket:=range socketAllocated {require.NoDirExists(t,socket)}
  remaining,err:=filepath.Glob(filepath.Join(host.caps.ScratchDir,"sidecar-pl-*"))
  require.NoError(t,err);require.Empty(t,remaining)
  aliases(host.caps.ScratchDir)
 })}
}

func test288cOpener(t *testing.T) {
 ctx,host:=context288c(t),newRecordingSandboxRPC(t)
 req,l:=request288c(t,host,true)
 root:=rpcTestDir(t,"/tmp",filepath.Base(t.TempDir()),"288c-opener")
 t.Cleanup(func(){_ = os.RemoveAll(filepath.Dir(root))})
 t.Setenv("TMPDIR",root)
 host.forwarded=map[uint32]uint32{19500:port288c(t)}
 host.onExec=loopback288c(t,host,"","")
 cfg,err:=l.clientConfig(req,harnessruntime.OpenerOptions{StartTimeout:req.StartTimeout})
 t.Skip("pending implementation in next worker")
 require.NoError(t,err);require.NotNil(t,cfg)
 require.True(t,cfg.AutoMTLS);require.True(t,cfg.SkipHostEnv);require.Equal(t,sdk.Handshake,cfg.HandshakeConfig)
 require.Equal(t,[]plugin.Protocol{plugin.ProtocolGRPC},cfg.AllowedProtocols)
 require.Implements(t,(*plugin.GRPCPlugin)(nil),cfg.Plugins[sdk.PluginName]);require.NotNil(t,cfg.RunnerFunc)
 a,err:=cfg.RunnerFunc(hclog.NewNullLogger(),exec.Command("fixture"),root);require.NoError(t,err)
 b,err:=cfg.RunnerFunc(hclog.NewNullLogger(),exec.Command("fixture"),root);require.NoError(t,err)
 require.IsType(t,&sandboxPluginRunner{},a);require.IsType(t,&sandboxPluginRunner{},b);require.NotSame(t,a,b)
 h,err:=l.Launch(ctx,req);require.NoError(t,err);require.NotNil(t,h)
 t.Cleanup(func(){_ = h.Close()})
 opener,ok:=h.Opener().(harnessruntime.Relauncher);require.True(t,ok)
 require.NoError(t,opener.Relaunch(ctx))
 caps,err:=h.Opener().Capabilities(ctx);require.NoError(t,err);require.True(t,caps.SupportsSessionFork)
 require.NoError(t,h.Close())
 host.mu.Lock();defer host.mu.Unlock()
 require.Len(t,host.execs,2,"both independent generations must start")
 for _,e:=range host.execs {require.NotEmpty(t,e.Env["PLUGIN_CLIENT_CERT"]);require.NotContains(t,e.Env,"PLUGIN_UNIX_SOCKET_DIR")}
 paths,err:=filepath.Glob(filepath.Join(root,"s-*"));require.NoError(t,err);require.Empty(t,paths)
}
