const assert = require('node:assert/strict');
const { spawnSync } = require('node:child_process');
const { mkdtempSync, writeFileSync, readFileSync, readdirSync, statSync, existsSync, rmSync } = require('node:fs');
const { tmpdir } = require('node:os');
const { join, resolve } = require('node:path');
const { test } = require('node:test');

const root = resolve(__dirname, '..');
const index = 'sha256:' + '1'.repeat(64);
const revision = '4'.repeat(40);
const dispatchEndpoint = 'repos/{owner}/{repo}/actions/workflows/gateway-image.yml/dispatches';
const dockerStub = `#!/usr/bin/env node
const fs = require('node:fs');
const crypto = require('node:crypto');
const path = require('node:path');
const args = process.argv.slice(2);
const scenario = process.env.SCENARIO;
const work = process.env.FIXTURE_DIR;
fs.appendFileSync(work + '/commands', JSON.stringify(['docker', ...args]) + '\\n');
const digest = digit => 'sha256:' + digit.repeat(64);
const emit = value => console.log(JSON.stringify(value));
const manifests = [
  {digest:digest('2'),platform:{os:'linux',architecture:'amd64'}},
  {digest:digest('3'),platform:{os:'linux',architecture:'arm64'}},
  {digest:digest('4'),platform:{os:'unknown',architecture:'unknown'},annotations:{'vnd.docker.reference.type':'attestation-manifest'}}
];
if (args[0] === 'buildx' && args[1] === 'inspect') process.exit(scenario === 'missing-builder' ? 1 : 0);
if (args[0] === 'version') {
  console.log('linux/' + (process.env.RUNNER_ARCH || 'amd64'));
} else if (args[0] === 'buildx' && args[1] === 'build') {
  if (scenario === 'build-failure') process.exit(1);
  const platform = args[args.indexOf('--platform') + 1];
  fs.writeFileSync(args[args.indexOf('--metadata-file')+1], JSON.stringify({'containerimage.digest':digest(platform === 'linux/arm64' ? 'b' : platform === 'linux/amd64' ? 'a' : '1')}));
} else if (args[0] === 'buildx' && args[1] === 'imagetools' && args[2] === 'inspect') {
  if (args[3].endsWith(digest('a')) || args[3].endsWith(digest('b'))) {
    const arm = args[3].endsWith(digest('b'));
    emit({digest:digest(arm ? 'b' : 'a'),manifests:[manifests[arm ? 1 : 0],manifests[2]]});
  } else if (args[3].includes('@') || args[3].includes(':multiarch-')) {
    if (scenario === 'missing-arm64') manifests.splice(1,1);
    if (scenario === 'duplicate-platform') manifests.push(manifests[0]);
    if (scenario === 'different-merged-child') manifests[1].digest = digest('9');
    emit({digest:digest('1'),manifests});
  } else if (fs.existsSync(work + '/promoted')) {
    emit({digest:digest(scenario === 'wrong-published-digest' ? '9' : '1'),manifests});
  } else {
    const count = Number(fs.existsSync(work+'/reads') ? fs.readFileSync(work+'/reads','utf8') : 0);
    fs.writeFileSync(work+'/reads',String(count+1));
    if (scenario === 'new-target') { console.error('manifest unknown'); process.exit(1); }
    if (scenario === 'registry-error') { console.error('unauthorized'); process.exit(1); }
    emit({digest:digest(scenario === 'changed-before-promotion' || (scenario === 'concurrent-publisher' && count > 0) ? '9' : '0')});
  }
} else if (args[0] === 'buildx' && args[1] === 'imagetools' && args[2] === 'create') {
  if (!args[args.indexOf('--tag')+1].includes(':multiarch-')) fs.writeFileSync(work+'/promoted','yes');
} else if (args[0] === 'image' && args[1] === 'inspect') {
  const arm = args[2].includes(digest('3')) || args[2] === digest('7') || (args[2].endsWith(':latest') && process.env.RUNNER_ARCH === 'arm64');
  if (args.includes('{{.Id}}')) console.log(digest(arm ? '7' : '6'));
  else if (args.includes('{{.Architecture}}')) console.log(arm ? 'arm64' : 'amd64');
  else emit({Os:'linux',Architecture:arm ? 'arm64' : 'amd64'});
} else if (args[0] === 'image' && args[1] === 'save') {
  fs.writeFileSync(args[args.indexOf('--output') + 1],args.at(-1));
} else if (args[0] === 'create') {
  console.log(args.at(-1) === digest('7') ? 'fixture-scan-arm64' : 'fixture-scan-amd64');
} else if (args[0] === 'cp') {
  const hash = data => crypto.createHash('sha256').update(data).digest('hex');
  if (args[1].endsWith('/security/.')) {
    const architecture = args[1].includes('arm64') ? 'arm64' : 'amd64';
    const sources = [{Path:'go.step.sm/crypto',Version:'v0.91.1'},{Path:'github.com/smallstep/certificates',Version:'v0.30.2'}];
    const proof = JSON.stringify({version:1,sources,artifacts:['caddy','platform'].map(name => ({
      path:name === 'caddy' ? '/usr/bin/caddy' : '/usr/local/bin/platform',
      sha256:hash(name + '-fixture'),goos:'linux',goarch:architecture,cryptoVersion:'v0.58.0',packageCount:100,moduleCount:20
    }))}) + '\\n';
    fs.writeFileSync(path.join(args[2],'evidence.json'),proof);
    fs.writeFileSync(path.join(args[2],'openpgp.vex.json'),JSON.stringify({
      '@context':'https://openvex.dev/ns/v0.2.0','@id':'urn:sha256:' + hash(proof),
      statements:[{vulnerability:{name:'GO-2026-5932'},status:'not_affected',justification:'vulnerable_code_not_present',
        products:[{'@id':'pkg:golang/golang.org/x/crypto@v0.58.0'}]}]
    }));
  } else {
    const name = path.basename(args[1]);
    fs.writeFileSync(args[2],scenario === 'scan-evidence-tampered' && name === 'caddy' ? 'tampered' : name + '-fixture');
  }
} else if (args[0] === 'run') {
  const arm = args.includes('linux/arm64');
  if (scenario === 'arm64-run-failure' && arm) process.exit(1);
  console.log(arm ? 'fixture-arm64' : 'fixture-amd64');
} else if (args[0] === 'exec') {
  if (args[2] === '/bin/sh') {
    if (scenario === 'arm64-exits-before-elf' && args[1] === 'fixture-arm64') {
      console.error('container is not running');
      process.exit(1);
    }
    console.log(args[1] === 'fixture-arm64' && scenario !== 'wrong-elf' ? '183\\n183' : '62\\n62');
  }
  if (args[3] === 'version') console.log(scenario === 'wrong-caddy-version' ? 'v2.11.4 fixture' : 'v2.11.9 fixture');
  if (args[3] === 'list-modules') console.log('dns.providers.azure');
} else if (args[0] === 'container' && args[1] === 'inspect') {
  if (args.includes('{{json .State}}')) {
    const arm = args[2] === 'fixture-arm64';
    const countFile = work + '/state-' + args[2];
    const count = fs.existsSync(countFile) ? Number(fs.readFileSync(countFile,'utf8')) : 0;
    fs.writeFileSync(countFile,String(count+1));
    const stopped = arm && (scenario === 'arm64-startup-exit' || (scenario === 'arm64-exits-before-elf' && count > 0));
    emit({Status:stopped ? 'exited' : 'running',Running:!stopped,ExitCode:stopped ? 255 : 0,OOMKilled:false,Error:''});
  } else emit({'8080/tcp':[{HostIp:'127.0.0.1',HostPort:'28080'}]});
} else if (args[0] === 'logs') {
  if (scenario === 'arm64-startup-exit' || scenario === 'arm64-exits-before-elf') console.log('exec /usr/local/bin/platform: exec format error');
}
`;
const curlStub = `#!/usr/bin/env node
const fs = require('node:fs');
const args = process.argv.slice(2);
fs.appendFileSync(process.env.FIXTURE_DIR+'/commands',JSON.stringify(['curl',...args])+'\\n');
if (process.env.SCENARIO === 'unready' && args.at(-1).endsWith('/readyz')) process.exit(22);
if (args.includes('--write-out')) process.stdout.write(process.env.SCENARIO === 'auth-bypass' ? '200' : '401');
const output = args[args.indexOf('--output')+1];
if (output && output !== '/dev/null') fs.writeFileSync(output,'{}');
`;
const trivyStub = `#!/usr/bin/env node
const fs = require('node:fs');
const args = process.argv.slice(2);
fs.appendFileSync(process.env.FIXTURE_DIR+'/commands',JSON.stringify(['trivy',...args])+'\\n');
console.error('fixture diagnostic: ' + args[0]);
const report = {Results:[
  {Type:'gobinary',Target:'usr/bin/caddy'},{Type:'gobinary',Target:'usr/local/bin/platform'}
],Metadata:{fixture:'not-for-summary'}};
if (args[0] === 'sbom') {
  const bom = JSON.parse(fs.readFileSync(args.at(-1),'utf8'));
  report.Results = [{Type:'gobinary',Packages:bom.components.map(component => ({Name:component.name,Version:component.version}))}];
}
fs.writeFileSync(args[args.indexOf('--output')+1],JSON.stringify(report));
if (process.env.SCENARIO === 'scan-tool-error' && args.includes('--vex')) process.exit(1);
if (process.env.SCENARIO === 'scan-vulnerability' && args.includes('--vex') &&
    (process.env.TRIVY_IGNORE_UNFIXED !== 'true' || args.includes('--ignore-unfixed=false'))) process.exit(Number(args[args.indexOf('--exit-code')+1]));
`;

function run(scenario, command = ['sh', join(__dirname, 'publish-multiarch.sh'), 'example/gateway:latest'], overrides = {}) {
  const directory = mkdtempSync(join(tmpdir(), 'gateway-publish-test-'));
  try {
    writeFileSync(join(directory, 'docker'), dockerStub, { mode: 0o755 });
    writeFileSync(join(directory, 'curl'), curlStub, { mode: 0o755 });
    writeFileSync(join(directory, 'trivy'), trivyStub, { mode: 0o755 });
    writeFileSync(join(directory, 'gh'), `#!/usr/bin/env node
const args = process.argv.slice(2);
require('node:fs').appendFileSync(process.env.FIXTURE_DIR+'/commands', JSON.stringify(['gh',...args])+'\\n');
const scenario = process.env.SCENARIO;
const query = response => require('node:child_process').execFileSync('jq', ['-r',args[args.indexOf('--jq')+1]], {
  input:JSON.stringify(response), stdio:['pipe','inherit','inherit']
});
if (args[0] === 'api' && args.includes('${dispatchEndpoint}')) {
  if (scenario === 'dispatch-failure') { console.error('dispatch rejected'); process.exit(1); }
  if (scenario === 'missing-run-id') process.exit(0);
  const id = Number(process.env.FIXTURE_RUN_ID || 19753168420);
  const response = {workflow_run_id:scenario === 'invalid-run-id' ? 'not-an-id' : id, html_url:'https://github.com/example/gateway/actions/runs/'+id};
  query(response);
} else if (args[0] === 'api' && args[1].endsWith('/logs')) {
  if (scenario === 'logs-unavailable') process.exit(1);
  console.log('not-for-summary');
  console.log('2026-12-14T13:46:20.12Z Trivy raw-image: completed (exit 0, 6s)');
  console.log('2026-12-14T13:46:20.34Z Trivy final-image: policy-blocked (exit 42, 1s)\\r');
  console.log('2026-12-14T13:46:20.56Z Trivy final-image: policy-blocked (exit 42, 1s) not-for-summary');
} else if (args[0] === 'api') console.log(scenario === 'unpushed' ? '8'.repeat(40) : '${revision}');
if (args[0] === 'workflow' && scenario === 'dispatch-failure') process.exit(1);
if (args[0] === 'run' && args[1] === 'watch') {
  console.log('native (arm64): in_progress');
  if (scenario === 'watch-failure') process.exit(7);
  if (scenario === 'workflow-failure' || scenario === 'logs-unavailable') process.exit(1);
}
if (args[0] === 'run' && args[1] === 'view') {
  const url = 'https://github.com/example/gateway/actions/runs/'+args[2];
  query({workflowName:'Gateway image',headSha:'${revision}',url,status:'completed',conclusion:'failure',jobs:[
    {databaseId:10,name:'prepare',conclusion:'success'},
    {databaseId:11,name:'native (amd64, ubuntu-24.04)',url:url+'/job/11',conclusion:'failure',
      steps:[{name:'Checkout',number:1,conclusion:'success'},{name:'Verify image',number:6,conclusion:'failure'}]},
    {databaseId:12,name:'native (arm64, ubuntu-24.04-arm)',conclusion:'success'}
  ]});
}
`, {mode:0o755});
    writeFileSync(join(directory, 'git'), `#!/bin/sh
if [ "$1" = -C ]; then shift 2; fi
case "$1" in
  status) if [ "$SCENARIO" = dirty ]; then echo ' M changed'; fi ;;
  symbolic-ref) echo main ;;
  rev-parse) echo '${revision}' ;;
  describe) echo fixture ;;
  *) exit 1 ;;
esac
`, {mode:0o755});
    const result = spawnSync(command[0], command.slice(1), {
      cwd: root,
      encoding: 'utf8',
      env: { ...process.env, TMPDIR: directory, PATH: directory + ':' + process.env.PATH, FIXTURE_DIR: directory, SCENARIO: scenario, MULTIARCH_BUILDER: 'fixture-builder', IMAGE: 'example/gateway:latest', PUSH_IMAGE: '', ...overrides }
    });
    const log = join(directory, 'commands');
    const commands = existsSync(log) ? readFileSync(log, 'utf8').trim().split('\n').map(line => JSON.parse(line)) : [];
    return { ...result, commands };
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
}

const promotions = result => result.commands.filter(command => command.slice(0, 4).join(' ') === 'docker buildx imagetools create');

test('local Trivy logs survive publisher cleanup only for failed checks', t => {
  const dir = mkdtempSync(join(tmpdir(), 'gateway logs-'));
  t.after(() => rmSync(dir, {recursive:true,force:true}));
  const env = { TMPDIR: dir, GITHUB_ACTIONS: 'false', GATEWAY_CI_REPORT: '' };
  for (const [scenario, expected] of [['scan-vulnerability', 'policy-blocked (exit 42'], ['scan-tool-error', 'tool-error (exit 1']]) {
    const result = run(scenario, undefined, env);
    assert.equal(result.status, 1, result.stderr);
    const path = result.stderr.match(/Local Trivy logs retained for .* \(linux\/amd64\): (.+)/)?.[1];
    assert.ok(path?.startsWith(join(dir, 'gateway-trivy.')), result.stderr);
    assert.equal(statSync(path).mode & 0o077, 0);
    assert.deepEqual(readdirSync(path).sort(), ['dependencies.log', 'final-image.log', 'raw-image.log']);
    assert.match(readFileSync(join(path, 'dependencies.log'), 'utf8'), /fixture diagnostic: sbom/);
    const log = readFileSync(join(path, 'final-image.log'), 'utf8');
    assert.ok(log.includes(expected), log);
    assert.ok(result.stderr.includes(log), result.stderr);
    assert.doesNotMatch(log, /not-for-summary/);
  }
  const retained = readdirSync(dir).sort();
  assert.equal(retained.length, 2);
  const success = run('success', undefined, env);
  assert.equal(success.status, 0, success.stderr);
  assert.match(success.stderr, /Trivy final-image: completed/);
  assert.doesNotMatch(success.stderr, /logs retained/);
  assert.deepEqual(readdirSync(dir).sort(), retained);
});

test('ambient ignore-unfixed cannot bypass the publishing vulnerability gate', () => {
  const result = run('scan-vulnerability', undefined, { TRIVY_IGNORE_UNFIXED: 'true', TRIVY_SEVERITY: 'CRITICAL' });
  assert.notEqual(result.status, 0);
  assert.equal(promotions(result).length, 0);
});

test('an older Caddy runtime cannot be promoted', () => {
  const result = run('wrong-caddy-version');
  assert.notEqual(result.status, 0);
  assert.equal(promotions(result).length, 0);
});

for (const scenario of ['arm64-startup-exit', 'arm64-exits-before-elf']) {
  test(`${scenario} reports startup diagnostics, not a wrong ELF architecture`, () => {
    const result = run(scenario);
    assert.notEqual(result.status, 0);
    assert.equal(promotions(result).length, 0);
    assert.match(result.stderr, /exec format error/);
    assert.match(result.stderr, /"ExitCode":255/);
    assert.doesNotMatch(result.stderr, /Wrong ELF architecture/);
    assert(result.commands.some(command => command[1] === 'logs' && command.at(-1) === 'fixture-arm64'));
    assert(result.commands.some(command => command[1] === 'rm' && command.at(-1) === 'fixture-arm64'));
  });
}

test('a genuine ELF mismatch still blocks promotion', () => {
  const result = run('wrong-elf');
  assert.notEqual(result.status, 0);
  assert.equal(promotions(result).length, 0);
  assert.match(result.stderr, /Wrong ELF architecture/);
});

test('both architectures are verified before promoting the immutable candidate', () => {
  const result = run('success');
  assert.equal(result.status, 0, result.stderr);
  const build = result.commands.find(command => command[1] === 'buildx' && command[2] === 'build');
  assert.equal(build[build.indexOf('--platform') + 1], 'linux/amd64,linux/arm64');
  assert.match(build[build.indexOf('--tag') + 1], /^example\/gateway:multiarch-/);
  assert.equal(promotions(result).length, 1);
  assert.equal(promotions(result)[0].at(-1), 'example/gateway@' + index);
  const containers = result.commands.filter(command => command[1] === 'run');
  assert.equal(containers.length, 2);
  assert(containers.every(command => !command.includes('-v') && command.includes('GATEWAY_DOCKER_ENABLED=false')));
  assert.deepEqual(result.commands.filter(command => command[1] === 'rm').map(command => command.at(-1)), ['fixture-scan-amd64', 'fixture-amd64', 'fixture-scan-arm64', 'fixture-arm64']);
  assert.equal(result.commands.filter(command => command[0] === 'trivy').length, 6);
  assert(!result.commands.some(command => command[1] === 'push'));
});

for (const scenario of ['missing-builder', 'build-failure', 'missing-arm64', 'duplicate-platform', 'arm64-run-failure', 'wrong-elf', 'unready', 'auth-bypass', 'concurrent-publisher', 'registry-error', 'scan-vulnerability', 'scan-evidence-tampered']) {
  test(`${scenario} cannot update the target tag`, () => {
    const result = run(scenario);
    assert.notEqual(result.status, 0);
    assert.equal(promotions(result).length, 0);
    assert(result.commands.filter(command => command[1] === 'rm').every(command => /^fixture-(scan-)?(amd64|arm64)$/.test(command.at(-1))));
  });
}

test('a new target can be published, but post-promotion mismatch is reported', () => {
  assert.equal(run('new-target').status, 0);
  const result = run('wrong-published-digest');
  assert.notEqual(result.status, 0);
  assert.match(result.stderr, /Published digest differs/);
  assert(!result.stderr.includes('has not updated'));
});

test('start.sh push dispatches the pushed commit and selected latest tag without Docker', () => {
  for (const overrides of [{ IMAGE: 'example/custom:old' }, { IMAGE: 'local', PUSH_IMAGE: 'example/custom@sha256:' + '8'.repeat(64) }]) {
    const result = run('success', ['sh', join(root, 'start.sh'), 'push'], overrides);
    assert.equal(result.status, 0, result.stderr);
    assert(!result.commands.some(command => command[0] === 'docker'));
    const dispatch = result.commands.find(command => command[0] === 'gh' && command[1] === 'workflow');
    assert.deepEqual(dispatch, ['gh','workflow','run','gateway-image.yml','--ref','main','-f','mode=push','-f','image=example/custom:latest','-f','expected_sha='+revision]);
    assert(!result.commands.some(command => command[1] === 'run' || command.includes(dispatchEndpoint)));
  }
});

test('make docker-push retains an explicitly supplied release tag', () => {
  const result = run('success', ['make', 'docker-push', 'IMAGE=example/gateway:release-test']);
  assert.equal(result.status, 0, result.stderr);
  const promotion = promotions(result)[0];
  assert.equal(promotion[promotion.indexOf('--tag') + 1], 'example/gateway:release-test');
});

test('start.sh build dispatches build-only and rejects a non-Docker-Hub push', () => {
  const build = run('success', ['sh', join(root, 'start.sh'), 'build']);
  assert.equal(build.status, 0, build.stderr);
  assert(build.commands.some(command => command[0] === 'gh' && command.includes('mode=build')));
  assert(!build.commands.some(command => command[0] === 'docker'));
  const invalid = run('success', ['sh', join(root, 'start.sh'), 'push'], { PUSH_IMAGE: 'registry.example.test/gateway' });
  assert.notEqual(invalid.status, 0);
  assert.equal(promotions(invalid).length, 0);
  assert(!invalid.commands.some(command => command[1] === 'workflow'));
});

test('dispatch does not build unpushed changes or report a rejected dispatch as accepted', () => {
  for (const scenario of ['dirty', 'unpushed', 'dispatch-failure']) {
    const result = run(scenario, ['sh', join(root, 'start.sh'), '--build']);
    assert.notEqual(result.status, 0);
    assert.doesNotMatch(result.stdout, /Dispatched /);
    assert.equal(result.commands.some(command => command[1] === 'workflow'), scenario === 'dispatch-failure');
  }
});

test('build and push follow aliases show progress for exactly the run GitHub returned', () => {
  for (const [command, option, id] of [['build','--follow','19753168420'], ['--push','-f','19753168421'], ['--build','follow','19753168422']]) {
    const result = run('success', ['sh', join(root, 'start.sh'), command, option], {
      FIXTURE_RUN_ID:id, PUSH_IMAGE:'example/release:old'
    });
    assert.equal(result.status, 0, result.stderr);
    const mode = command.replace(/^--/, '');
    const [, dispatch, watch] = result.commands;
    assert.equal(result.commands.length, 3); // Commit check, one dispatch, one watch; never look up the latest run.
    for (const arg of [dispatchEndpoint, 'POST', 'ref=main', 'inputs[mode]='+mode, 'inputs[expected_sha]='+revision,
      'inputs[image]=example/'+(mode === 'push' ? 'release' : 'gateway')+':latest', 'return_run_details=true']) {
      assert(dispatch.includes(arg), arg);
    }
    assert.deepEqual(watch, ['gh','run','watch',id,'--exit-status']);
    assert(result.stdout.includes('https://github.com/example/gateway/actions/runs/'+id));
    assert.match(result.stdout, /native \(arm64\): in_progress/);
  }
});

test('follow passes through the watch exit status and leaves a way to resume the same run', () => {
  const result = run('watch-failure', ['sh', join(root, 'start.sh'), 'push', 'follow']);
  assert.equal(result.status, 7, result.stderr);
  assert.match(result.stdout, /gh run watch 19753168420 --exit-status/);
  assert.equal(result.commands.filter(command => command.includes(dispatchEndpoint)).length, 1);
  assert(!result.commands.some(command => command[1] === 'workflow'));
  assert(!result.commands.some(command => command[2] === 'view'));
});

test('failed follow prints only the failed job’s stage markers and preserves the failure', () => {
  const result = run('workflow-failure', ['sh', join(root, 'start.sh'), 'build', 'follow']);
  assert.equal(result.status, 1);
  assert.equal(result.commands.filter(command => command.includes(dispatchEndpoint)).length, 1);
  assert.equal(result.commands.find(command => command[2] === 'view')[3], '19753168420');
  assert.deepEqual(result.commands.filter(command => command.at(-1).endsWith('/logs')), [
    ['gh', 'api', 'repos/{owner}/{repo}/actions/jobs/11/logs']
  ]);
  assert.match(result.stderr, /native \(amd64, ubuntu-24\.04\): Verify image/);
  assert.match(result.stderr, /19753168420\/job\/11#step:6:1/);
  assert.match(result.stderr, /13:46:20 UTC\s+Trivy final-image\s+policy-blocked\s+exit 42\s+1s/);
  assert.doesNotMatch(result.stderr + result.stdout, /not-for-summary/);
});

test('ci-logs reads an existing run without requiring a clean tree or dispatching anything', () => {
  const result = run('dirty', ['sh', join(root, 'start.sh'), 'ci-logs', '1234']);
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stdout, /run 1234 \(4444444\): failure/);
  assert.match(result.stdout, /raw-image\s+completed\s+exit 0\s+6s/);
  assert.deepEqual(result.commands.map(c => c.slice(0, 3)), [
    ['gh', 'run', 'view'], ['gh', 'api', 'repos/{owner}/{repo}/actions/jobs/11/logs']
  ]);
  const invalid = run('dirty', ['sh', join(root, 'start.sh'), 'ci-logs', '--latest']);
  assert.notEqual(invalid.status, 0);
  assert.deepEqual(invalid.commands, []);
});

test('unavailable logs do not hide the failed step or change the watch result', () => {
  const result = run('logs-unavailable', ['sh', join(root, 'start.sh'), 'push', '-f']);
  assert.equal(result.status, 1);
  assert.match(result.stderr, /Verify image/);
  assert.match(result.stderr, /No verification markers available/);
  assert.doesNotMatch(result.stderr, /policy-blocked/);
});

test('follow never guesses a run or redispatches after a rejection or an unusable run ID', () => {
  for (const scenario of ['dispatch-failure', 'missing-run-id', 'invalid-run-id']) {
    const result = run(scenario, ['sh', join(root, 'start.sh'), 'build', '-f']);
    assert.notEqual(result.status, 0);
    assert.equal(result.commands.filter(command => command.includes(dispatchEndpoint)).length, 1);
    assert(!result.commands.some(command => ['workflow','run'].includes(command[1])));
    assert.match(result.stderr, scenario === 'dispatch-failure' ? /dispatch rejected/ : /run ID/);
  }
});

test('invalid follow arguments are rejected before dispatch or local lifecycle changes', () => {
  for (const args of [['build','--other'], ['push','-f','follow'], ['start','-f'], ['stop','follow'], ['restore','--follow']]) {
    const result = run('success', ['sh', join(root, 'start.sh'), ...args]);
    assert.notEqual(result.status, 0);
    assert.deepEqual(result.commands, []);
  }
});

const publisher = join(__dirname, 'publish-multiarch.sh');
const target = 'example/gateway:latest';
const ci = (scenario, args, arch) => run(scenario, ['sh', publisher, ...args], {RUNNER_ARCH: arch || 'amd64'});
const updatesTarget = result => promotions(result).some(c => c[c.indexOf('--tag') + 1] === 'docker.io/'+target);

test('failed native verification keeps only a safe summary, never an export or receipt', t => {
  const dir = mkdtempSync(join(tmpdir(), 'gateway-checks-'));
  t.after(() => rmSync(dir, {recursive:true,force:true}));
  for (const [mode, arch, scenario, expected] of [
    ['build', 'amd64', 'scan-vulnerability', 'policy-blocked'],
    ['push', 'arm64', 'scan-tool-error', 'tool-error']
  ]) {
    const report = join(dir, arch + '.md');
    const output = join(dir, 'verified');
    const result = run(scenario, ['sh', publisher, '--ci-' + mode, target, arch, output], {
      RUNNER_ARCH: arch, GATEWAY_CI_REPORT: report
    });
    assert.notEqual(result.status, 0);
    assert.doesNotMatch(result.stderr, /Local Trivy logs retained/);
    const summary = readFileSync(report, 'utf8');
    assert.match(summary, /Image ID: `sha256:[a-f0-9]{64}`/);
    assert.match(summary, /\| dependencies \| completed \| 0 \|/);
    assert.ok(summary.includes(`| final-image | ${expected} |`), summary);
    assert.match(summary, /image verification.*publisher exit 1/);
    assert.doesNotMatch(summary, /not-for-summary|registryCredentials|fixture-token/);
    assert.ok(!existsSync(join(output, `image-${arch}.tar`)));
    assert.ok(!existsSync(join(output, `${arch}.json`)));
    assert.ok(!result.commands.some(c => c[1] === 'run' || c[1] === 'logs'));
    assert.equal(promotions(result).length, 0);
  }
});

test('native build-only scans and runs the image it exports without writing to a registry', t => {
  const dir = mkdtempSync(join(tmpdir(), 'gateway-native-build-'));
  t.after(() => rmSync(dir, {recursive:true,force:true}));
  const wrong = ci('success', ['--ci-build', target, 'arm64', dir], 'amd64');
  assert.notEqual(wrong.status, 0);
  assert(!wrong.commands.some(c => c.includes('build') || c.includes('--push')));
  const result = ci('success', ['--ci-build', target, 'arm64', dir], 'arm64');
  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.commands.filter(c => c[0] === 'trivy').length, 3);
  assert(result.commands.some(c => c.includes('--load') && c.includes('linux/arm64')));
  assert(result.commands.some(c => c[1] === 'run' && c.at(-1) === 'sha256:'+'7'.repeat(64)));
  assert(!result.commands.some(c => c.includes('--push') || c.includes('imagetools') || c.some(a => a.includes('push=true'))));
  assert.equal(readFileSync(join(dir,'image-arm64.tar'),'utf8'),target);
});

test('native publication joins only two verified child digests from this commit and guards the old target', t => {
  const dir = mkdtempSync(join(tmpdir(), 'gateway-native-push-'));
  t.after(() => rmSync(dir, {recursive:true,force:true}));
  for (const invalid of ['localhost/gateway:latest', 'another.registry.test/org/gateway:latest', 'example/gateway:not-latest']) {
    const refused = ci('success', ['--ci-baseline', invalid]);
    assert.notEqual(refused.status, 0);
    assert.equal(refused.commands.length, 0);
  }
  const baseline = ci('success', ['--ci-baseline', target]);
  assert.equal(baseline.status, 0, baseline.stderr);
  const previous = baseline.stdout.trim();
  const promote = ['--ci-promote', target, previous, dir];
  for (const arch of ['amd64','arm64']) {
    if (arch === 'arm64') {
      const failed = ci('arm64-startup-exit', ['--ci-push',target,arch,dir], arch);
      assert.notEqual(failed.status, 0);
      assert.equal(existsSync(join(dir,'arm64.json')),false);
      assert.notEqual(ci('success',promote).status,0);
    }
    const result = ci('success', ['--ci-push',target,arch,dir], arch);
    assert.equal(result.status,0,result.stderr);
    assert(result.commands.some(c => c.includes('type=image,name=docker.io/example/gateway,push-by-digest=true,name-canonical=true,push=true')));
    assert(!updatesTarget(result));
  }
  for (const scenario of ['different-merged-child','changed-before-promotion']) {
    const rejected = ci(scenario,promote);
    assert.notEqual(rejected.status,0);
    assert(!updatesTarget(rejected));
  }
  const result = ci('success',promote);
  assert.equal(result.status,0,result.stderr);
  assert(updatesTarget(result));
  assert.equal(promotions(result).at(-1).at(-1),'docker.io/example/gateway@'+index);
  const arm = join(dir,'arm64.json');
  writeFileSync(arm, JSON.stringify({...JSON.parse(readFileSync(arm)),commit:'another-checkout'}));
  const stale = ci('success',promote);
  assert.notEqual(stale.status,0);
  assert.equal(promotions(stale).length,0);
});