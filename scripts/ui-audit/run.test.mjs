// run.test.mjs — unit tests for the audit tool's pure logic.
//
//   node --test scripts/ui-audit/
//
// These cover the parts where a silent mistake would corrupt the whole
// report: path mapping between the local artifacts and the evidence branch,
// JSON extraction from a model reply, colour normalisation, and the class
// name extraction that decides which findings exist at all.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

import { evidenceRelPath, normalizeColor, findColorLiterals } from './util.mjs';
import { extractJSON } from './review.mjs';
import { readGlobalTokens, readDefinedClasses, readUsedClasses } from './rules/static.mjs';
import { runRuntimeRules } from './rules/runtime.mjs';
import { collectProbe } from './probe.mjs';

test('evidenceRelPath maps artifact paths onto the evidence branch', () => {
  const runId = '20261025-2015';
  assert.equal(
    evidenceRelPath(`artifacts/ui-audit/${runId}/screenshots/root.png`, runId),
    `docs/ui-audit/${runId}/screenshots/root.png`,
  );
  assert.equal(
    evidenceRelPath(`artifacts/ui-audit/${runId}/screenshots/root.png`, runId, 'evidence/ui'),
    `evidence/ui/${runId}/screenshots/root.png`,
  );
});

test('evidenceRelPath never emits a path that escapes the run directory', () => {
  const runId = '20261025-2015';
  const out = evidenceRelPath('artifacts/ui-audit/other/screenshots/x.png', runId);
  assert.ok(out.startsWith(`docs/ui-audit/${runId}/`));
  assert.ok(!out.includes('..'));
});

test('normalizeColor folds the spellings the codebase actually uses', () => {
  assert.equal(normalizeColor('#FFF'), '#ffffff');
  assert.equal(normalizeColor('#ffffff'), '#ffffff');
  assert.equal(normalizeColor('#64748B'), '#64748b');
  assert.equal(normalizeColor('rgb(30, 41, 59)'), '#1e293b');
  assert.equal(normalizeColor('rgba(30, 41, 59, 1)'), '#1e293b');
  assert.notEqual(normalizeColor('rgba(30, 41, 59, 0.5)'), '#1e293b');
});

test('findColorLiterals does not treat ids or hex-like words as colours', () => {
  const found = findColorLiterals('color: #fff; border: 1px solid #e2e8f0; /* #123456 */');
  const values = found.map((f) => f.normalized);
  assert.ok(values.includes('#ffffff'));
  assert.ok(values.includes('#e2e8f0'));
  // The one inside the comment is still found by the raw scanner; the rules
  // layer strips comments before counting, so this only pins the scanner.
  assert.equal(found.length, 3);
});

test('extractJSON prefers the last fenced json block', () => {
  const text = ['```json', '[{"id":"a"}]', '```', 'noise', '```json', '[{"id":"b"}]', '```'].join('\n');
  assert.deepEqual(extractJSON(text), [{ id: 'b' }]);
});

test('extractJSON falls back to a bare array', () => {
  assert.deepEqual(extractJSON('here you go: [{"id":"x","verdict":"keep"}] done'), [
    { id: 'x', verdict: 'keep' },
  ]);
});

test('extractJSON survives braces inside strings', () => {
  const text = '[{"id":"a","detail":"use {var} here"}]';
  assert.deepEqual(extractJSON(text), [{ id: 'a', detail: 'use {var} here' }]);
});

test('extractJSON returns null rather than throwing on garbage', () => {
  assert.equal(extractJSON('no json at all'), null);
  assert.equal(extractJSON('```json\n[{"broken":\n```'), null);
});

test('the global palette is read from index.css', () => {
  const tokens = readGlobalTokens();
  assert.ok(tokens.size > 15, `expected a populated palette, got ${tokens.size}`);
  assert.ok(tokens.has('#4f46e5'), 'primary colour should be a token');
  assert.ok(tokens.get('#4f46e5').names.includes('--color-primary'));
});

test('class names used in JSX are extracted from every quoting style', () => {
  const used = readUsedClasses();
  assert.ok(used.has('btn'), 'plain className="btn" should register');
  assert.ok(used.has('btn-primary'), 'plain className should register');
  // A template literal contributes its static text …
  assert.ok(used.has('req-row'), 'template literal static text should register');
  // … but not the tokens that live inside the interpolation.
  assert.ok(!used.has('r'), 'identifiers inside a hole must not become classes');
  assert.ok(!used.has('==='), 'operators inside a hole must not become classes');
  // A dynamic prefix is not a class on its own.
  assert.ok(!used.has('status-'), 'dynamic class prefixes must be skipped');
});

test('class names are defined in the stylesheets', () => {
  const defined = readDefinedClasses();
  assert.ok(defined.has('btn-primary'), 'index.css defines .btn-primary');
  assert.ok(defined.has('status-badge'), 'index.css defines .status-badge');
});

test('a runtime finding is identified by the rule that produced it', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'uia-runtime-'));
  try {
    const probeDir = path.join(dir, 'probe');
    fs.mkdirSync(probeDir);
    // Two routes that paint the same role differently — the exact shape the
    // R11 rule exists to catch.
    const mk = (height) => ({
      roles: {
        'btn-primary': {
          [`h=${height}`]: {
            fingerprint: { fontSize: '13px', height, padding: '8px 16px' },
            count: 2,
            samples: ['button.btn-primary "Go"'],
          },
        },
      },
    });
    fs.writeFileSync(path.join(probeDir, 'a.json'), JSON.stringify(mk('36px')));
    fs.writeFileSync(path.join(probeDir, 'b.json'), JSON.stringify(mk('54px')));
    const manifest = {
      routes: [
        { slug: 'a', path: '/a', group: 'core', screenshot: 'artifacts/ui-audit/x/screenshots/a.png', sha256: 'aa' },
        { slug: 'b', path: '/b', group: 'core', screenshot: 'artifacts/ui-audit/x/screenshots/b.png', sha256: 'bb' },
      ],
    };
    const { findings } = runRuntimeRules(manifest, probeDir);
    assert.ok(findings.length >= 1, 'the drift between two routes is reported');
    for (const f of findings) {
      assert.ok(f.id.startsWith(f.rule), `${f.id} must name the rule ${f.rule} that produced it`);
    }
    // The stub-page finding lives in the same file but is a different rule,
    // so its id must not claim to be an R11.
    const stub = findings.find((f) => f.rule === 'R12');
    if (stub) assert.ok(stub.id.startsWith('R12'));
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

// ── R11: a link is compared per component, not per tag ────────────────
// The R11 rule answers "does the same control look the same on every
// page?". An <a> used to be filed under one catch-all role ('link'), so
// the sidebar nav row (.nav-item) and the settings tab rail
// (.settings-tab) shared a role and were reported as one control
// rendering two ways. Anchors now carry a component-based role
// (link:nav-item, link:settings-tab) and the catch-all role is skipped.
//
// R11 groups the variants of a role by the bucket key the probe recorded
// (the fingerprint key), and it only compares a role that appears on more
// than one route — both facts matter for the fixtures below: two routes
// form two variants only when their bucket keys differ, and a property
// lands in the reported differences only when its value differs.

/** One rendered element inside a role bucket. */
function linkBucket(fingerprint, count, sample) {
  return { fingerprint, count, samples: [sample] };
}

/**
 * Write one probe file per route and run the runtime rules over them.
 * Each route is { slug, path, roles } — `roles` maps a role name to its
 * bucket key and the bucket itself, exactly as the probe writes it.
 */
function runRuntimeRulesOver(routes) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'uia-link-'));
  try {
    const probeDir = path.join(dir, 'probe');
    fs.mkdirSync(probeDir);
    for (const r of routes) {
      fs.writeFileSync(path.join(probeDir, `${r.slug}.json`), JSON.stringify({ roles: r.roles }));
    }
    const manifest = {
      routes: routes.map((r) => ({
        slug: r.slug,
        path: r.path,
        name: r.slug,
        group: 'core',
        screenshot: `artifacts/ui-audit/x/screenshots/${r.slug}.png`,
        sha256: r.slug,
      })),
    };
    return runRuntimeRules(manifest, probeDir);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

test('R11 still reports one link component rendering two ways on two pages', () => {
  // The same component (the sidebar nav row) painted with different
  // metrics on two pages is real drift and must still be reported — the
  // fix narrows what gets compared, it does not stop comparing.
  const { findings, routesCompared } = runRuntimeRulesOver([
    {
      slug: 'a',
      path: '/',
      roles: {
        'link:nav-item': {
          'padding=10 20 10 20': linkBucket(
            { fontSize: '14px', padding: '10 20 10 20', borderRadius: '0', border: '0 0 0 3', height: '41' },
            8,
            'a.nav-item "项目"',
          ),
        },
      },
    },
    {
      slug: 'b',
      path: '/wizard',
      roles: {
        'link:nav-item': {
          'padding=8 16 8 16': linkBucket(
            { fontSize: '14px', padding: '8 16 8 16', borderRadius: '4', border: '0 0 2 0', height: '39' },
            8,
            'a.nav-item "仪表盘"',
          ),
        },
      },
    },
  ]);
  const drift = findings.filter((f) => f.rule === 'R11');
  assert.equal(routesCompared, 2, 'both routes took part in the comparison');
  assert.ok(drift.length >= 1, 'the same component rendering two ways across pages is reported');
  assert.ok(
    drift.some((f) => f.signature.includes('link:nav-item')),
    'the finding names the component it compared',
  );
});

test('R11 does not compare two different link components with each other', () => {
  // The sidebar nav row and the settings tab rail are different controls.
  // They live under different roles now, so there is nothing to compare
  // and the rule must stay quiet.
  const { findings, routesCompared } = runRuntimeRulesOver([
    {
      slug: 'a',
      path: '/',
      roles: {
        'link:nav-item': {
          'nav=10 20 10 20': linkBucket(
            { fontSize: '14px', padding: '10 20 10 20', borderRadius: '0', border: '0 0 0 3', height: '41' },
            8,
            'a.nav-item "项目"',
          ),
        },
      },
    },
    {
      slug: 'b',
      path: '/settings',
      roles: {
        'link:settings-tab': {
          'tab=8 16 8 16': linkBucket(
            { fontSize: '14px', padding: '8 16 8 16', borderRadius: '4', border: '0 0 2 0', height: '39' },
            13,
            'a.settings-tab "令牌"',
          ),
        },
      },
    },
  ]);
  const drift = findings.filter((f) => f.rule === 'R11');
  assert.equal(routesCompared, 2, 'both routes took part in the comparison');
  assert.equal(drift.length, 0, 'two different link components are not one control');
});

test('R11 skips the catch-all link role', () => {
  // An anchor with no class of its own is a Markdown link, a bare URL or
  // an inline-styled link. Those share no widget, so the catch-all role
  // carries no comparable control and must not produce a finding.
  const { findings, routesCompared } = runRuntimeRulesOver([
    {
      slug: 'a',
      path: '/',
      roles: {
        link: {
          'plain=10 20 10 20': linkBucket(
            { fontSize: '14px', padding: '10 20 10 20', height: '41' },
            3,
            'a "https://example.com"',
          ),
        },
      },
    },
    {
      slug: 'b',
      path: '/settings',
      roles: {
        link: {
          'plain=8 16 8 16': linkBucket(
            { fontSize: '14px', padding: '8 16 8 16', height: '39' },
            3,
            'a "https://example.org"',
          ),
        },
      },
    },
  ]);
  const drift = findings.filter((f) => f.rule === 'R11');
  assert.equal(routesCompared, 2, 'both routes took part in the comparison');
  assert.equal(drift.length, 0, 'a class-less anchor has no widget to compare across pages');
});

test('the probe names a link role after the component, not the tag', () => {
  // The root-cause change sits in the probe, not in the runtime rule: an
  // anchor used to be filed under one catch-all 'link' role no matter
  // which widget it was, so the cross-page rule held the sidebar nav row
  // (.nav-item) against the settings tab rail (.settings-tab) as if they
  // were one control. The role now carries the component's base class.
  //
  // The comparison-side cases pin what the runtime rule does with those
  // roles; this case pins where the roles come from, so the naming cannot
  // silently collapse back into one bucket.
  const baseStyle = {
    fontSize: '14px',
    fontWeight: '400',
    lineHeight: '21px',
    fontFamily: 'Inter, sans-serif',
    paddingTop: '10px',
    paddingRight: '20px',
    paddingBottom: '10px',
    paddingLeft: '20px',
    borderTopLeftRadius: '0px',
    borderTopWidth: '0px',
    borderRightWidth: '0px',
    borderBottomWidth: '0px',
    borderLeftWidth: '3px',
    borderTopColor: 'transparent',
    color: 'rgb(100, 116, 139)',
    backgroundColor: 'rgba(0, 0, 0, 0)',
    height: '41px',
    minWidth: '0px',
    boxShadow: 'none',
    display: 'flex',
  };

  const anchor = (cls, text, style = {}) => ({
    tagName: 'A',
    textContent: text,
    style: { ...baseStyle, ...style },
    getAttribute: (name) => (name === 'class' ? cls : null),
  });

  // The two components the false positive held side by side, painted with
  // their real metrics, plus an anchor with no class of its own.
  const navItem = anchor('nav-item', '项目');
  const settingsTab = anchor('settings-tab', '令牌', {
    paddingTop: '8px',
    paddingRight: '16px',
    paddingBottom: '8px',
    paddingLeft: '16px',
    borderTopLeftRadius: '4px',
    borderBottomWidth: '2px',
    borderLeftWidth: '0px',
    height: '39px',
  });
  const plainLink = anchor('', 'https://example.com', { borderLeftWidth: '0px' });

  // collectProbe() runs inside a browser page; it only reaches for the
  // DOM globals, so a stub is enough to drive it from Node.
  const previous = {
    document: globalThis.document,
    getComputedStyle: globalThis.getComputedStyle,
    location: globalThis.location,
  };
  globalThis.document = {
    title: 'probe stub',
    documentElement: { tagName: 'HTML' },
    body: { tagName: 'BODY', innerText: '' },
    querySelectorAll: () => [navItem, settingsTab, plainLink],
  };
  globalThis.getComputedStyle = (el) => el.style || baseStyle;
  globalThis.location = { href: 'https://example.test/' };

  try {
    const probe = collectProbe();

    assert.ok(probe.roles['link:nav-item'], 'the sidebar nav row gets its own role');
    assert.ok(probe.roles['link:settings-tab'], 'the settings tab rail gets its own role');
    assert.ok(probe.roles['link'], 'an anchor without a class keeps the catch-all role');

    // Each component keeps its own metrics under its own role - the two
    // rows the false positive compared are now two buckets.
    const navFingerprint = Object.values(probe.roles['link:nav-item'])[0].fingerprint;
    const tabFingerprint = Object.values(probe.roles['link:settings-tab'])[0].fingerprint;
    assert.equal(navFingerprint.padding, '10 20 10 20');
    assert.equal(tabFingerprint.padding, '8 16 8 16');

    // Only the class-less anchor may fall into the catch-all role.
    const bare = Object.values(probe.roles['link']);
    assert.equal(bare.length, 1, 'the catch-all role holds one bucket');
    assert.equal(bare[0].count, 1, 'only the class-less anchor lands in the catch-all role');

    // The sample keeps the component readable in the report.
    const navSamples = Object.values(probe.roles['link:nav-item'])[0].samples;
    assert.deepEqual(navSamples, ['a.nav-item "项目"']);
  } finally {
    for (const [key, value] of Object.entries(previous)) {
      if (value === undefined) delete globalThis[key];
      else globalThis[key] = value;
    }
  }
});
