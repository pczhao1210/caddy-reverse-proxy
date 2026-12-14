const assert = require('node:assert/strict');
const { spawnSync } = require('node:child_process');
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

test('launcher removes only the inspected ID of a managed container', () => {
  const owned = launcher('stop', 'other different true\nedge selected true');
  assert.equal(owned.status, 0, owned.stderr);
  assert.match(owned.stderr, /rm -f selected\n/);
  const foreign = launcher('stop', 'edge foreign false');
  assert.notEqual(foreign.status, 0);
  assert.match(foreign.stderr, /unmanaged/);
  assert.doesNotMatch(foreign.stderr, /rm -f/);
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
