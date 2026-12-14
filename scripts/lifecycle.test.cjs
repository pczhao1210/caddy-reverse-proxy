const assert = require('node:assert/strict');
const { spawnSync } = require('node:child_process');
const { randomBytes } = require('node:crypto');
const { mkdtempSync, rmSync, writeFileSync } = require('node:fs');
const { tmpdir } = require('node:os');
const { join, resolve } = require('node:path');
const { test } = require('node:test');

const root = resolve(__dirname, '..');

function launcher(command, listing) {
  const home = mkdtempSync(join(tmpdir(), 'gateway-lifecycle-'));
  try {
    writeFileSync(join(home, 'docker'), `#!/bin/sh
echo "$@" >&2
case "$1 $2" in
  "container ls") printf '%s\\n' "$LISTING" ;;
  "info "|"rm -f"|"image inspect"|"image rm") ;;
  *) exit 90 ;;
esac
`, { mode: 0o755 });
    return spawnSync('sh', ['start.sh', command], {
      cwd: root, encoding: 'utf8',
      env: { PATH: home + ':' + process.env.PATH, HOME: home, CONTAINER_NAME: 'edge', LISTING: listing }
    });
  } finally {
    rmSync(home, { recursive: true, force: true });
  }
}

function deployment(script) {
  return spawnSync('bash', ['-c', 'source deploy/vm/deploy.sh\naz() { echo "unexpected CLI call" >&2; exit 90; }\n' + script], {
    cwd: root, encoding: 'utf8', env: { HOME: tmpdir(), PATH: process.env.PATH }
  });
}

test('sample Compose profiles forward shared settings without sharing the Docker socket or volume', () => {
  const projects = new Set();
  const dataVolumes = new Set();
  for (const proxy of [false, true]) {
    const profile = proxy ? 'docker-compose.socket-proxy.yml' : 'docker-compose.yml';
    const result = spawnSync('docker', ['compose', '--env-file', '/dev/null', '-f', join(root, 'deploy/vm', profile), 'config', '--format', 'json'], {
      cwd: root, encoding: 'utf8',
      env: {
        PATH: process.env.PATH, HOME: process.env.HOME,
        GATEWAY_ADMIN_TOKEN: randomBytes(24).toString('hex'),
        GATEWAY_MANAGEMENT_HOST: 'console.example.test', GATEWAY_MANAGEMENT_PORT: '18080',
        GATEWAY_CERTIFICATE_SUBJECTS: '*.example.test', GATEWAY_CERTIFICATE_DNS_PROVIDER: 'azure'
      }
    });
    assert.equal(result.status, 0, result.error?.message || result.stderr);
    const config = JSON.parse(result.stdout);
    const platform = config.services.platform;
    projects.add(config.name);
    dataVolumes.add(config.volumes['gateway-data'].name);
    assert.equal(platform.environment.GATEWAY_MANAGEMENT_HOST, 'console.example.test');
    assert.equal(platform.environment.GATEWAY_CERTIFICATE_SUBJECTS, '*.example.test');
    assert.equal(platform.environment.GATEWAY_CERTIFICATE_DNS_PROVIDER, 'azure');
    assert.ok(platform.ports.some(port => port.host_ip === '127.0.0.1' && String(port.published) === '18080'));
    assert.ok(platform.volumes.some(volume => volume.target === '/data'));
    assert.equal(platform.volumes.some(volume => volume.target === '/var/run/docker.sock'), !proxy);
    assert.equal(config.services.httpbin.labels['caddy.enable'], 'true');
    if (proxy) {
      assert.equal(platform.environment.GATEWAY_DOCKER_ENDPOINT, 'http://docker-socket-proxy:2375');
      assert.equal(config.networks['gateway-control'].internal, true);
      assert.deepEqual(Object.keys(config.services['docker-socket-proxy'].networks), ['gateway-control']);
    }
  }
  assert.equal(projects.size, 2);
  assert.ok(!projects.has('vm'));
  assert.equal(dataVolumes.size, 2);
});

test('launcher removes only the inspected ID of a managed container', () => {
  const owned = launcher('stop', 'other different true\nedge selected true');
  assert.equal(owned.status, 0, owned.stderr);
  assert.match(owned.stderr, /rm -f selected\n/);
  const foreign = launcher('stop', 'edge foreign false');
  assert.notEqual(foreign.status, 0);
  assert.match(foreign.stderr, /unmanaged/);
  assert.doesNotMatch(foreign.stderr, /rm -f/);
});

test('restore without a data directory still handles the selected image', () => {
  const result = launcher('restore', '');
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stderr, /image rm /);
});

test('VM metadata uses one TSV row and new VNet skips the existing subnet picker successfully', () => {
  const result = deployment(`
    LOCATION=fixture
    az() {
      case "$*" in
        *'--query [[architecture,hyperVGeneration]]'*) printf 'x64\\tV2\\n' ;;
        *'--query [architecture,hyperVGeneration]'*) printf 'x64\\nV2\\n' ;;
        *) return 90 ;;
      esac
    }
    resolve_image_requirements
    VNET_ACTION=create SUBNET_ACTION=create-with-vnet
    choose_subnet
    echo "$IMAGE_ARCHITECTURE $IMAGE_HYPERV_GENERATION $SUBNET_ACTION"
  `);
  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.stdout.trim(), 'x64 V2 create-with-vnet');
  const incomplete = deployment('LOCATION=fixture; az() { echo x64; }; resolve_image_requirements');
  assert.notEqual(incomplete.status, 0);
  assert.match(incomplete.stderr, /incomplete architecture metadata/);
});

test('Azure preflight distinguishes an empty inventory from conflicts and read failures', () => {
  for (const [response, success] of [['return 0', true], ['echo Edge', false], ['return 1', false]]) {
    const result = deployment(`az() { ${response}; }\nrequire_absent edge network nic list --resource-group rg`);
    assert.equal(result.status === 0, success, result.stderr);
  }
});

test('rollback requires verified ownership before any resource deletion', () => {
  for (const tag of ['this-run', 'foreign', '']) {
    const result = deployment(`
      RESOURCE_GROUP=rg DEPLOYMENT_RUN=this-run
      az() {
        case "$3" in
          show) echo '${tag}' ;;
          delete) echo deleting ;;
          list) return 0 ;;
          *) return 90 ;;
        esac
      }
      rollback_tagged edge network nsg
    `);
    assert.equal(result.status === 0, tag === 'this-run');
    assert.equal(result.stdout.includes('deleting'), tag === 'this-run');
  }
  const changed = deployment(`
    VNET_RESOURCE_GROUP=rg VNET_NAME=vnet SUBNET_NAME=app SUBNET_CREATED_ETAG=initial
    az() { if [[ "$4" == show ]]; then echo changed; else echo deleting; fi; }
    rollback_subnet
  `);
  assert.notEqual(changed.status, 0);
  assert.equal(changed.stdout, '');
});
