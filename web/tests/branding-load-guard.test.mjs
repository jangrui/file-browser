import assert from 'node:assert/strict';
import fs from 'node:fs';
import { registerHooks } from 'node:module';
import path from 'node:path';
import { describe, it, beforeEach, afterEach } from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const testDir = path.dirname(fileURLToPath(import.meta.url));
const srcDir = path.resolve(testDir, '../src');

// 解析 src 内无后缀的 TypeScript 模块导入，直接测生产源码。
registerHooks({
  resolve(specifier, context, nextResolve) {
    if (
      (specifier.startsWith('./') || specifier.startsWith('../')) &&
      context.parentURL?.startsWith('file://') &&
      !path.extname(specifier)
    ) {
      const parentDir = path.dirname(fileURLToPath(context.parentURL));
      for (const ext of ['.ts', '.tsx']) {
        const candidate = path.resolve(parentDir, `${specifier}${ext}`);
        if (fs.existsSync(candidate)) {
          return { url: pathToFileURL(candidate).href, shortCircuit: true };
        }
      }
    }
    return nextResolve(specifier, context);
  },
});

function jsonResponse(body, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'content-type': 'application/json' },
  });
}

function createFetchMock(routes) {
  const calls = [];
  const impl = async (input, init = {}) => {
    const url = new URL(String(input), 'http://127.0.0.1');
    const method = (init.method || 'GET').toUpperCase();
    const call = { method, pathname: url.pathname, search: url.search, body: init.body };
    calls.push(call);
    const handler = routes[`${method} ${url.pathname}`] ?? routes[url.pathname];
    if (!handler) return jsonResponse({ error: { code: 'not_found', message: 'not found' } }, 404);
    return handler(call, url);
  };
  return { calls, impl };
}

const sampleInfo = {
  version: 'test',
  branding: {
    name: '示例工作台',
    subtitle: '团队文件空间',
    logo_url: 'https://example.invalid/logo.png',
    favicon_url: 'https://example.invalid/favicon.ico',
    primary_color: '#1f5fa8',
    default_theme: 'dark',
    login_title: '欢迎登录',
    login_description: '请使用平台账号登录。',
    login_notice: '维护公告',
    footer: '页脚信息',
  },
  features: {},
  auth: { providers: [{ id: 'local', name: '账号密码', type: 'local', login_url: '/api/v1/auth/login' }] },
};

const sampleMe = {
  user: { id: 1, username: 'admin', role: 'admin' },
  permissions: ['*'],
};

const { useSession } = await import(pathToFileURL(path.join(srcDir, 'store/session.ts')).href);
const { usePreferences } = await import(pathToFileURL(path.join(srcDir, 'store/preferences.ts')).href);
const brandingDraftModule = await import(pathToFileURL(path.join(srcDir, 'pages/brandingDraft.ts')).href);
const {
  BRAND_FIELDS,
  APPEARANCE_FIELDS,
  applyBrandingBatch,
  canWriteBranding,
  getChangedFields,
  resolveBrandingBatchState,
  resolveBrandingRetryState,
  toDraft,
} = brandingDraftModule;

const originalFetch = globalThis.fetch;

describe('system/info 读取状态与品牌外观写入门禁', () => {
  beforeEach(() => {
    usePreferences.setState({ themeMode: 'system' });
    useSession.setState({
      status: 'loading',
      me: null,
      info: null,
      infoStatus: 'idle',
      infoError: null,
      providers: [{ id: 'local', name: '账号密码', type: 'local', login_url: '/api/v1/auth/login' }],
      error: null,
    });
  });

  afterEach(() => {
    globalThis.fetch = originalFetch;
  });

  it('bootstrap 中 /api/v1/system/info 返回 503 时标记 error 且禁止写入和恢复默认', async () => {
    const mock = createFetchMock({
      'GET /api/v1/system/info': () => jsonResponse({ error: { code: 'unavailable', message: '服务暂不可用' } }, 503),
      'GET /api/v1/auth/providers': () => jsonResponse({ items: [], total: 0 }),
      'GET /api/v1/auth/me': () => jsonResponse(sampleMe),
    });
    globalThis.fetch = mock.impl;

    await useSession.getState().bootstrap();

    const state = useSession.getState();
    assert.equal(state.status, 'authenticated');
    assert.equal(state.info, null);
    assert.equal(state.infoStatus, 'error');
    assert.equal(state.infoError, '服务暂不可用');
    assert.equal(canWriteBranding(state.infoStatus, state.info), false);

    // 即使直接触发保存或恢复默认，也不应发出任何 PUT/DELETE 请求。
    const mutations = [];
    const saveResult = await applyBrandingBatch({
      action: 'save',
      targetFields: ['name'],
      draft: { ...toDraft(), name: '误覆盖名称' },
      canWrite: canWriteBranding(state.infoStatus, state.info),
      put: async (field, value) => mutations.push(['PUT', field, value]),
      remove: async (field) => mutations.push(['DELETE', field]),
      refresh: async () => useSession.getState().refreshInfo(),
      formatErr: (reason) => (reason instanceof Error ? reason.message : String(reason)),
    });
    const resetResult = await applyBrandingBatch({
      action: 'reset',
      targetFields: BRAND_FIELDS,
      draft: toDraft(),
      canWrite: canWriteBranding(state.infoStatus, state.info),
      put: async (field, value) => mutations.push(['PUT', field, value]),
      remove: async (field) => mutations.push(['DELETE', field]),
      refresh: async () => useSession.getState().refreshInfo(),
      formatErr: (reason) => (reason instanceof Error ? reason.message : String(reason)),
    });
    const appearanceReset = await applyBrandingBatch({
      action: 'reset',
      targetFields: APPEARANCE_FIELDS,
      draft: toDraft(),
      canWrite: canWriteBranding(state.infoStatus, state.info),
      put: async (field, value) => mutations.push(['PUT', field, value]),
      remove: async (field) => mutations.push(['DELETE', field]),
      refresh: async () => useSession.getState().refreshInfo(),
      formatErr: (reason) => (reason instanceof Error ? reason.message : String(reason)),
    });

    assert.equal(saveResult.ok, false);
    assert.equal(resetResult.ok, false);
    assert.equal(appearanceReset.ok, false);
    assert.deepEqual(mutations, []);
  });

  it('providers 失败但 system/info 成功时不应误锁品牌与外观配置', async () => {
    const mock = createFetchMock({
      'GET /api/v1/system/info': () => jsonResponse(sampleInfo),
      'GET /api/v1/auth/providers': () => jsonResponse({ error: { code: 'err', message: 'providers down' } }, 503),
      'GET /api/v1/auth/me': () => jsonResponse(sampleMe),
    });
    globalThis.fetch = mock.impl;

    await useSession.getState().bootstrap();

    const state = useSession.getState();
    assert.equal(state.infoStatus, 'ready');
    assert.equal(state.infoError, null);
    assert.equal(state.error, 'providers down');
    assert.equal(canWriteBranding(state.infoStatus, state.info), true);
  });

  it('system/info 失败后重试成功会切到 ready 并开放写入', async () => {
    let attempts = 0;
    const mock = createFetchMock({
      'GET /api/v1/system/info': () => {
        attempts += 1;
        if (attempts === 1) {
          return jsonResponse({ error: { code: 'unavailable', message: '暂时失败' } }, 503);
        }
        return jsonResponse(sampleInfo);
      },
      'GET /api/v1/auth/providers': () => jsonResponse({ items: [], total: 0 }),
      'GET /api/v1/auth/me': () => jsonResponse(sampleMe),
    });
    globalThis.fetch = mock.impl;

    await useSession.getState().bootstrap();
    assert.equal(useSession.getState().infoStatus, 'error');
    assert.equal(canWriteBranding(useSession.getState().infoStatus, useSession.getState().info), false);

    await useSession.getState().refreshInfo();
    const state = useSession.getState();
    assert.equal(attempts, 2);
    assert.equal(state.infoStatus, 'ready');
    assert.equal(state.infoError, null);
    assert.equal(state.info?.branding?.name, '示例工作台');
    assert.equal(canWriteBranding(state.infoStatus, state.info), true);
  });

  it('刷新失败时保留已读取信息但把 infoStatus 置为 error，阻止后续盲写', async () => {
    let shouldFail = false;
    const mock = createFetchMock({
      'GET /api/v1/system/info': () => {
        if (shouldFail) {
          return jsonResponse({ error: { code: 'unavailable', message: '刷新失败' } }, 503);
        }
        return jsonResponse(sampleInfo);
      },
      'GET /api/v1/auth/providers': () => jsonResponse({ items: [], total: 0 }),
      'GET /api/v1/auth/me': () => jsonResponse(sampleMe),
    });
    globalThis.fetch = mock.impl;

    await useSession.getState().bootstrap();
    assert.equal(useSession.getState().infoStatus, 'ready');

    shouldFail = true;
    await assert.rejects(() => useSession.getState().refreshInfo());

    const state = useSession.getState();
    assert.equal(state.info?.branding?.name, '示例工作台');
    assert.equal(state.infoStatus, 'error');
    assert.equal(state.infoError, '刷新失败');
    assert.equal(canWriteBranding(state.infoStatus, state.info), false);
  });

  it('并发 refreshInfo 时过期的失败响应不会覆盖较新的成功响应', async () => {
    let rejectFirst;
    let resolveSecond;
    let callCount = 0;
    globalThis.fetch = async () => {
      callCount += 1;
      if (callCount === 1) {
        return new Promise((_resolve, reject) => {
          rejectFirst = () => reject(new TypeError('network down'));
        });
      }
      return new Promise((resolve) => {
        resolveSecond = () => resolve(jsonResponse(sampleInfo));
      });
    };

    const first = useSession.getState().refreshInfo().catch(() => 'caught-first');
    const second = useSession.getState().refreshInfo();
    resolveSecond();
    await second;
    rejectFirst();
    await first;

    const state = useSession.getState();
    assert.equal(state.infoStatus, 'ready');
    assert.equal(state.infoError, null);
    assert.equal(state.info?.branding?.name, '示例工作台');
  });

  it('逐项保存中途失败时会汇报已生效项、失败项和未处理项，并仅需重试剩余项', async () => {
    const serverBranding = { ...sampleInfo.branding };
    const draft = { ...toDraft(serverBranding), name: '新名称', subtitle: '新副标题', footer: '新页脚' };
    const changed = getChangedFields(draft, toDraft(serverBranding), BRAND_FIELDS);
    assert.deepEqual(changed, ['name', 'subtitle', 'footer']);

    const sent = [];
    let failSubtitle = true;
    const result = await applyBrandingBatch({
      action: 'save',
      targetFields: changed,
      draft,
      canWrite: true,
      put: async (field, value) => {
        sent.push([field, value]);
        if (field === 'subtitle' && failSubtitle) {
          throw new Error('HTTP 500');
        }
        serverBranding[field] = value;
      },
      remove: async (field) => {
        sent.push([field, 'DELETE']);
        serverBranding[field] = '';
      },
      refresh: async () => {
        useSession.setState({ info: { ...sampleInfo, branding: { ...serverBranding } }, infoStatus: 'ready', infoError: null });
      },
      formatErr: (reason) => (reason instanceof Error ? reason.message : String(reason)),
    });

    assert.equal(result.ok, false);
    assert.equal(result.refreshFailed, false);
    assert.deepEqual(result.succeeded, ['name']);
    assert.equal(result.failed, 'subtitle');
    assert.deepEqual(result.pending, ['footer']);
    assert.match(result.error, /已生效：平台名称/);
    assert.match(result.error, /保存「副标题」失败：HTTP 500/);
    assert.match(result.error, /未处理：页脚/);
    assert.deepEqual(sent, [
      ['name', '新名称'],
      ['subtitle', '新副标题'],
    ]);

    // 刷新后，已生效项不再出现在待保存列表，仅重试剩余项。
    const remaining = getChangedFields(draft, toDraft(serverBranding), BRAND_FIELDS);
    assert.deepEqual(remaining, ['subtitle', 'footer']);

    failSubtitle = false;
    sent.length = 0;
    const retryResult = await applyBrandingBatch({
      action: 'save',
      targetFields: remaining,
      draft,
      canWrite: true,
      put: async (field, value) => {
        sent.push([field, value]);
        serverBranding[field] = value;
      },
      remove: async (field) => {
        sent.push([field, 'DELETE']);
        serverBranding[field] = '';
      },
      refresh: async () => {
        useSession.setState({ info: { ...sampleInfo, branding: { ...serverBranding } }, infoStatus: 'ready', infoError: null });
      },
      formatErr: (reason) => (reason instanceof Error ? reason.message : String(reason)),
    });

    assert.equal(retryResult.ok, true);
    assert.deepEqual(sent, [
      ['subtitle', '新副标题'],
      ['footer', '新页脚'],
    ]);
  });

  it('全部写入成功但后续 refreshInfo 失败时返回 refreshFailed 并提示重试', async () => {
    const result = await applyBrandingBatch({
      action: 'save',
      targetFields: ['name'],
      draft: { ...toDraft(sampleInfo.branding), name: '新名称' },
      canWrite: true,
      put: async () => undefined,
      remove: async () => undefined,
      refresh: async () => {
        throw new Error('服务暂不可用');
      },
      formatErr: (reason) => (reason instanceof Error ? reason.message : String(reason)),
    });

    assert.equal(result.ok, false);
    assert.equal(result.refreshFailed, true);
    assert.equal(result.failed, null);
    assert.deepEqual(result.succeeded, ['name']);
    assert.match(result.error, /已提交保存（平台名称）/);
    assert.match(result.error, /重新读取配置失败：服务暂不可用/);
  });

  it('恢复默认中途失败时会汇报已恢复项、失败项和未处理项', async () => {
    const result = await applyBrandingBatch({
      action: 'reset',
      targetFields: ['name', 'subtitle', 'logo_url'],
      draft: toDraft(sampleInfo.branding),
      canWrite: true,
      put: async () => undefined,
      remove: async (field) => {
        if (field === 'subtitle') throw new Error('删除失败');
      },
      refresh: async () => undefined,
      formatErr: (reason) => (reason instanceof Error ? reason.message : String(reason)),
    });

    assert.equal(result.ok, false);
    assert.deepEqual(result.succeeded, ['name']);
    assert.equal(result.failed, 'subtitle');
    assert.deepEqual(result.pending, ['logo_url']);
    assert.match(result.error, /已恢复：平台名称/);
    assert.match(result.error, /恢复默认「副标题」失败：删除失败/);
    assert.match(result.error, /未处理：Logo 地址/);
  });

  it('system/info 返回非对象 200 响应时按读取失败处理', async () => {
    globalThis.fetch = async (input) => {
      const url = new URL(String(input), 'http://127.0.0.1');
      if (url.pathname === '/api/v1/system/info') {
        return new Response('<html>bad gateway</html>', {
          status: 200,
          headers: { 'content-type': 'text/html' },
        });
      }
      if (url.pathname === '/api/v1/auth/providers') {
        return jsonResponse({ items: [], total: 0 });
      }
      return jsonResponse(sampleMe);
    };

    await useSession.getState().bootstrap();

    const state = useSession.getState();
    assert.equal(state.infoStatus, 'error');
    assert.equal(state.info, null);
    assert.equal(canWriteBranding(state.infoStatus, state.info), false);
    assert.equal(canWriteBranding('idle', sampleInfo), false);
    assert.equal(canWriteBranding('loading', sampleInfo), false);
  });

  it('逐项保存失败且随后的 refreshInfo 也失败时同时提示两部分错误', async () => {
    const result = await applyBrandingBatch({
      action: 'save',
      targetFields: ['name', 'subtitle', 'footer'],
      draft: { ...toDraft(sampleInfo.branding), name: '新名称', subtitle: '新副标题', footer: '新页脚' },
      canWrite: true,
      put: async (field) => {
        if (field === 'subtitle') throw new Error('写入失败');
      },
      remove: async () => undefined,
      refresh: async () => {
        throw new Error('HTTP 503');
      },
      formatErr: (reason) => (reason instanceof Error ? reason.message : String(reason)),
    });

    assert.equal(result.ok, false);
    assert.equal(result.refreshFailed, true);
    assert.deepEqual(result.succeeded, ['name']);
    assert.equal(result.failed, 'subtitle');
    assert.deepEqual(result.pending, ['footer']);
    assert.match(result.error, /已生效：平台名称/);
    assert.match(result.error, /未处理：页脚/);
    assert.match(result.error, /重新读取最新状态也失败（HTTP 503）/);
  });

  it('bootstrap 等待 /auth/me 期间较新的 refreshInfo 返回 503 时，旧请求不能重新打开写入门禁', async () => {
    let resolveMe;
    let markMeStarted;
    const meStarted = new Promise((resolve) => {
      markMeStarted = resolve;
    });
    let infoCalls = 0;
    globalThis.fetch = async (input) => {
      const url = new URL(String(input), 'http://127.0.0.1');
      if (url.pathname === '/api/v1/system/info') {
        infoCalls += 1;
        if (infoCalls === 1) return jsonResponse(sampleInfo);
        return jsonResponse({ error: { code: 'unavailable', message: '刷新失败' } }, 503);
      }
      if (url.pathname === '/api/v1/auth/providers') {
        return jsonResponse({ items: [], total: 0 });
      }
      if (url.pathname === '/api/v1/auth/me') {
        return new Promise((resolve) => {
          resolveMe = () => resolve(jsonResponse(sampleMe));
          markMeStarted();
        });
      }
      return jsonResponse({ error: { code: 'not_found', message: 'not found' } }, 404);
    };

    const boot = useSession.getState().bootstrap();
    await meStarted;

    await assert.rejects(() => useSession.getState().refreshInfo());
    assert.equal(useSession.getState().infoStatus, 'error');
    assert.equal(useSession.getState().infoError, '刷新失败');
    assert.equal(canWriteBranding(useSession.getState().infoStatus, useSession.getState().info), false);

    resolveMe();
    await boot;

    const state = useSession.getState();
    assert.equal(state.status, 'authenticated');
    assert.equal(state.me?.user?.username, 'admin');
    assert.equal(state.infoStatus, 'error');
    assert.equal(state.infoError, '刷新失败');
    assert.equal(canWriteBranding(state.infoStatus, state.info), false);
  });

  it('bootstrap 的 /auth/me 返回 401 或 500 时，也不能覆盖较新的 refreshInfo 失败状态', async () => {
    for (const meStatus of [401, 500]) {
      useSession.setState({
        status: 'loading',
        me: null,
        info: null,
        infoStatus: 'idle',
        infoError: null,
        providers: [{ id: 'local', name: '账号密码', type: 'local', login_url: '/api/v1/auth/login' }],
        error: null,
      });
      let resolveMe;
      let markMeStarted;
      const meStarted = new Promise((resolve) => {
        markMeStarted = resolve;
      });
      let infoCalls = 0;
      globalThis.fetch = async (input) => {
        const url = new URL(String(input), 'http://127.0.0.1');
        if (url.pathname === '/api/v1/system/info') {
          infoCalls += 1;
          if (infoCalls === 1) return jsonResponse(sampleInfo);
          return jsonResponse({ error: { code: 'unavailable', message: `刷新失败-${meStatus}` } }, 503);
        }
        if (url.pathname === '/api/v1/auth/providers') {
          return jsonResponse({ items: [], total: 0 });
        }
        if (url.pathname === '/api/v1/auth/me') {
          return new Promise((resolve) => {
            resolveMe = () => resolve(jsonResponse({ error: { code: 'err', message: `me-${meStatus}` } }, meStatus));
            markMeStarted();
          });
        }
        return jsonResponse({ error: { code: 'not_found', message: 'not found' } }, 404);
      };

      const boot = useSession.getState().bootstrap();
      await meStarted;

      await assert.rejects(() => useSession.getState().refreshInfo());
      resolveMe();
      await boot;

      const state = useSession.getState();
      assert.equal(state.status, meStatus === 401 ? 'anonymous' : 'error');
      assert.equal(state.infoStatus, 'error');
      assert.equal(state.infoError, `刷新失败-${meStatus}`);
      assert.equal(canWriteBranding(state.infoStatus, state.info), false);
    }
  });

  it('bootstrap 等待 /auth/me 期间较新的 refreshInfo 仍在加载或已成功时，旧请求不得覆盖新状态', async () => {
    const newerInfo = {
      ...sampleInfo,
      branding: { ...sampleInfo.branding, name: '较新名称' },
    };
    let resolveMe;
    let markMeStarted;
    const meStarted = new Promise((resolve) => {
      markMeStarted = resolve;
    });
    let resolveRefresh;
    let infoCalls = 0;
    globalThis.fetch = async (input) => {
      const url = new URL(String(input), 'http://127.0.0.1');
      if (url.pathname === '/api/v1/system/info') {
        infoCalls += 1;
        if (infoCalls === 1) {
          return jsonResponse({ error: { code: 'unavailable', message: '旧失败' } }, 503);
        }
        return new Promise((resolve) => {
          resolveRefresh = () => resolve(jsonResponse(newerInfo));
        });
      }
      if (url.pathname === '/api/v1/auth/providers') {
        return jsonResponse({ items: [], total: 0 });
      }
      if (url.pathname === '/api/v1/auth/me') {
        return new Promise((resolve) => {
          resolveMe = () => resolve(jsonResponse(sampleMe));
          markMeStarted();
        });
      }
      return jsonResponse({ error: { code: 'not_found', message: 'not found' } }, 404);
    };

    const boot = useSession.getState().bootstrap();
    await meStarted;

    const refresh = useSession.getState().refreshInfo();
    assert.equal(useSession.getState().infoStatus, 'loading');

    // 先让旧 bootstrap 完成，此时应保留较新 refreshInfo 的 loading 状态。
    resolveMe();
    await boot;
    assert.equal(useSession.getState().status, 'authenticated');
    assert.equal(useSession.getState().infoStatus, 'loading');
    assert.equal(canWriteBranding(useSession.getState().infoStatus, useSession.getState().info), false);

    resolveRefresh();
    await refresh;
    assert.equal(useSession.getState().infoStatus, 'ready');
    assert.equal(useSession.getState().info?.branding?.name, '较新名称');
    assert.equal(canWriteBranding(useSession.getState().infoStatus, useSession.getState().info), true);
  });

  it('并发 bootstrap 时较旧的 bootstrap 不能覆盖较新 bootstrap 的配置或登录状态', async () => {
    let resolveFirstMe;
    let markFirstMeStarted;
    const firstMeStarted = new Promise((resolve) => {
      markFirstMeStarted = resolve;
    });
    let infoCalls = 0;
    let meCalls = 0;
    let providerCalls = 0;
    const newerProviders = [{ id: 'new-provider', name: '新登录方式', type: 'oidc', login_url: '/api/v1/auth/oidc/new/login' }];
    globalThis.fetch = async (input) => {
      const url = new URL(String(input), 'http://127.0.0.1');
      if (url.pathname === '/api/v1/system/info') {
        infoCalls += 1;
        if (infoCalls === 1) return jsonResponse(sampleInfo);
        return jsonResponse({ error: { code: 'unavailable', message: '新引导失败' } }, 503);
      }
      if (url.pathname === '/api/v1/auth/providers') {
        providerCalls += 1;
        if (providerCalls === 1) {
          return jsonResponse({ items: [{ id: 'old', name: '旧方式', type: 'local', login_url: '/api/v1/auth/login' }], total: 1 });
        }
        return jsonResponse({ items: newerProviders, total: 1 });
      }
      if (url.pathname === '/api/v1/auth/me') {
        meCalls += 1;
        if (meCalls === 1) {
          return new Promise((resolve) => {
            resolveFirstMe = () => resolve(jsonResponse({ error: { code: 'unauthorized', message: 'expired' } }, 401));
            markFirstMeStarted();
          });
        }
        return jsonResponse(sampleMe);
      }
      return jsonResponse({ error: { code: 'not_found', message: 'not found' } }, 404);
    };

    const firstBoot = useSession.getState().bootstrap();
    await firstMeStarted;

    await useSession.getState().bootstrap();
    assert.equal(useSession.getState().status, 'authenticated');
    assert.equal(useSession.getState().infoStatus, 'error');

    resolveFirstMe();
    await firstBoot;

    const state = useSession.getState();
    assert.equal(state.status, 'authenticated');
    assert.equal(state.info, null);
    assert.equal(state.infoStatus, 'error');
    assert.equal(state.infoError, '新引导失败');
    assert.deepEqual(state.providers, newerProviders);
    assert.equal(canWriteBranding(state.infoStatus, state.info), false);
  });

  it('bootstrap 等待 /auth/me 期间已通过 setAuthenticated 登录时，旧 401 不得退出登录', async () => {
    let resolveMe;
    let markMeStarted;
    const meStarted = new Promise((resolve) => {
      markMeStarted = resolve;
    });
    globalThis.fetch = async (input) => {
      const url = new URL(String(input), 'http://127.0.0.1');
      if (url.pathname === '/api/v1/system/info') return jsonResponse(sampleInfo);
      if (url.pathname === '/api/v1/auth/providers') return jsonResponse({ items: [], total: 0 });
      if (url.pathname === '/api/v1/auth/me') {
        return new Promise((resolve) => {
          resolveMe = () => resolve(jsonResponse({ error: { code: 'unauthorized', message: 'expired' } }, 401));
          markMeStarted();
        });
      }
      return jsonResponse({ error: { code: 'not_found', message: 'not found' } }, 404);
    };

    const boot = useSession.getState().bootstrap();
    await meStarted;

    useSession.getState().setAuthenticated(sampleMe);
    resolveMe();
    await boot;

    const state = useSession.getState();
    assert.equal(state.status, 'authenticated');
    assert.equal(state.me?.user?.username, 'admin');
    assert.equal(state.infoStatus, 'ready');
    assert.equal(canWriteBranding(state.infoStatus, state.info), true);
  });

  it('bootstrap 等待 /auth/me 期间已通过 setAnonymous 登出时，旧 200 不得重新登录', async () => {
    let resolveMe;
    let markMeStarted;
    const meStarted = new Promise((resolve) => {
      markMeStarted = resolve;
    });
    globalThis.fetch = async (input) => {
      const url = new URL(String(input), 'http://127.0.0.1');
      if (url.pathname === '/api/v1/system/info') return jsonResponse(sampleInfo);
      if (url.pathname === '/api/v1/auth/providers') return jsonResponse({ items: [], total: 0 });
      if (url.pathname === '/api/v1/auth/me') {
        return new Promise((resolve) => {
          resolveMe = () => resolve(jsonResponse(sampleMe));
          markMeStarted();
        });
      }
      return jsonResponse({ error: { code: 'not_found', message: 'not found' } }, 404);
    };

    const boot = useSession.getState().bootstrap();
    await meStarted;

    useSession.getState().setAnonymous();
    resolveMe();
    await boot;

    const state = useSession.getState();
    assert.equal(state.status, 'anonymous');
    assert.equal(state.me, null);
    assert.equal(state.infoStatus, 'ready');
  });

  it('bootstrap 等待 /auth/me 期间 refresh 失败（401/500）时，status 不得停留在 loading', async () => {
    for (const status of [401, 500]) {
      useSession.setState({
        status: 'loading',
        me: null,
        info: null,
        infoStatus: 'idle',
        infoError: null,
        providers: [{ id: 'local', name: '账号密码', type: 'local', login_url: '/api/v1/auth/login' }],
        error: null,
      });
      let resolveMe;
      let markMeStarted;
      const meStarted = new Promise((resolve) => {
        markMeStarted = resolve;
      });
      let meCalls = 0;
      globalThis.fetch = async (input) => {
        const url = new URL(String(input), 'http://127.0.0.1');
        if (url.pathname === '/api/v1/system/info') return jsonResponse(sampleInfo);
        if (url.pathname === '/api/v1/auth/providers') return jsonResponse({ items: [], total: 0 });
        if (url.pathname === '/api/v1/auth/me') {
          meCalls += 1;
          if (meCalls === 1) {
            return new Promise((resolve) => {
              resolveMe = () => resolve(jsonResponse(sampleMe));
              markMeStarted();
            });
          }
          return jsonResponse({ error: { code: 'err', message: `refresh-${status}` } }, status);
        }
        return jsonResponse({ error: { code: 'not_found', message: 'not found' } }, 404);
      };

      const boot = useSession.getState().bootstrap();
      await meStarted;

      await assert.rejects(() => useSession.getState().refresh());
      resolveMe();
      await boot;

      const state = useSession.getState();
      assert.equal(state.status, status === 401 ? 'anonymous' : 'error');
      assert.equal(state.me, null);
      if (status === 500) {
        assert.equal(state.error, '无法确认登录状态');
      }
    }
  });

  it('bootstrap 等待 /system/info 期间被较新 refreshInfo 抢占时，旧响应不覆写状态与默认主题', async () => {
    let resolveOldInfo;
    let markInfoStarted;
    const infoStarted = new Promise((resolve) => {
      markInfoStarted = resolve;
    });
    let infoCalls = 0;
    globalThis.fetch = async (input) => {
      const url = new URL(String(input), 'http://127.0.0.1');
      if (url.pathname === '/api/v1/system/info') {
        infoCalls += 1;
        if (infoCalls === 1) {
          return new Promise((resolve) => {
            resolveOldInfo = () => resolve(jsonResponse({
              ...sampleInfo,
              branding: { ...sampleInfo.branding, name: '旧名称', default_theme: 'dark' },
            }));
            markInfoStarted();
          });
        }
        return jsonResponse({ error: { code: 'unavailable', message: '最新刷新失败' } }, 503);
      }
      if (url.pathname === '/api/v1/auth/providers') return jsonResponse({ items: [], total: 0 });
      if (url.pathname === '/api/v1/auth/me') return jsonResponse(sampleMe);
      return jsonResponse({ error: { code: 'not_found', message: 'not found' } }, 404);
    };

    const boot = useSession.getState().bootstrap();
    await infoStarted;

    await assert.rejects(() => useSession.getState().refreshInfo());
    assert.equal(useSession.getState().infoStatus, 'error');

    resolveOldInfo();
    await boot;

    const state = useSession.getState();
    assert.equal(state.infoStatus, 'error');
    assert.equal(state.infoError, '最新刷新失败');
    assert.equal(state.info, null);
    assert.equal(usePreferences.getState().themeMode, 'system');
  });

  it('旧 system/info 失败被较新 refreshInfo 覆写成功后，旧 /auth/me 返回 500 不应携带旧 infoError', async () => {
    let resolveMe;
    let markMeStarted;
    const meStarted = new Promise((resolve) => {
      markMeStarted = resolve;
    });
    let infoCalls = 0;
    globalThis.fetch = async (input) => {
      const url = new URL(String(input), 'http://127.0.0.1');
      if (url.pathname === '/api/v1/system/info') {
        infoCalls += 1;
        if (infoCalls === 1) {
          return jsonResponse({ error: { code: 'unavailable', message: '旧 info 错误' } }, 503);
        }
        return jsonResponse(sampleInfo);
      }
      if (url.pathname === '/api/v1/auth/providers') return jsonResponse({ items: [], total: 0 });
      if (url.pathname === '/api/v1/auth/me') {
        return new Promise((resolve) => {
          resolveMe = () => resolve(jsonResponse({ error: { code: 'err', message: 'me down' } }, 500));
          markMeStarted();
        });
      }
      return jsonResponse({ error: { code: 'not_found', message: 'not found' } }, 404);
    };

    const boot = useSession.getState().bootstrap();
    await meStarted;

    await useSession.getState().refreshInfo();
    assert.equal(useSession.getState().infoStatus, 'ready');

    resolveMe();
    await boot;

    const state = useSession.getState();
    assert.equal(state.status, 'error');
    assert.equal(state.error, '无法确认登录状态');
    assert.equal(state.infoStatus, 'ready');
    assert.equal(state.infoError, null);
  });

  it('providers 序号独立：旧 systemInfo 不污染 providers，且快速登录后退出仍保留 OIDC 入口', async () => {
    // 场景 A：旧 systemInfo 返回 oidc-old，随后被较新 refreshInfo 推进 infoSeq，providers() 失败时不应写入 oidc-old。
    let resolveProviders;
    let markProvidersStarted;
    const providersStarted = new Promise((resolve) => {
      markProvidersStarted = resolve;
    });
    let infoCalls = 0;
    const oidcOld = [{ id: 'oidc-old', name: '旧单点登录', type: 'oidc', login_url: '/api/v1/auth/oidc/old/login' }];
    globalThis.fetch = async (input) => {
      const url = new URL(String(input), 'http://127.0.0.1');
      if (url.pathname === '/api/v1/system/info') {
        infoCalls += 1;
        if (infoCalls === 1) return jsonResponse({ ...sampleInfo, auth: { providers: oidcOld } });
        return jsonResponse(sampleInfo);
      }
      if (url.pathname === '/api/v1/auth/providers') {
        return new Promise((resolve) => {
          resolveProviders = () => resolve(jsonResponse({ error: { code: 'err', message: 'down' } }, 503));
          markProvidersStarted();
        });
      }
      if (url.pathname === '/api/v1/auth/me') return jsonResponse(sampleMe);
      return jsonResponse({ error: { code: 'not_found', message: 'not found' } }, 404);
    };

    const bootA = useSession.getState().bootstrap();
    await providersStarted;
    await useSession.getState().refreshInfo();
    resolveProviders();
    await bootA;

    assert.equal(useSession.getState().providers[0].id, 'local');

    // 场景 B：bootstrap 尚未结束时用户快速完成登录（setAuthenticated），退出登录后仍应保留已拉取的 OIDC 入口。
    let resolveMeB;
    let markMeBStarted;
    const meBStarted = new Promise((resolve) => {
      markMeBStarted = resolve;
    });
    const oidcReal = [{ id: 'sso', name: '统一认证', type: 'oidc', login_url: '/api/v1/auth/oidc/sso/login' }];
    globalThis.fetch = async (input) => {
      const url = new URL(String(input), 'http://127.0.0.1');
      if (url.pathname === '/api/v1/system/info') return jsonResponse(sampleInfo);
      if (url.pathname === '/api/v1/auth/providers') return jsonResponse({ items: oidcReal, total: 1 });
      if (url.pathname === '/api/v1/auth/me') {
        return new Promise((resolve) => {
          resolveMeB = () => resolve(jsonResponse({ error: { code: 'unauthorized', message: 'expired' } }, 401));
          markMeBStarted();
        });
      }
      return jsonResponse({ error: { code: 'not_found', message: 'not found' } }, 404);
    };

    const bootB = useSession.getState().bootstrap();
    await meBStarted;
    useSession.getState().setAuthenticated(sampleMe);
    resolveMeB();
    await bootB;
    useSession.getState().setAnonymous();

    assert.equal(useSession.getState().status, 'anonymous');
    assert.deepEqual(useSession.getState().providers, oidcReal);
  });

  it('providers 返回非对象 200（null 或 HTML 字符串）时按格式异常处理，不抛原生 TypeError', async () => {
    const cases = [
      () => new Response('null', { status: 200, headers: { 'content-type': 'application/json' } }),
      () => new Response('<html>bad gateway</html>', { status: 200, headers: { 'content-type': 'text/html' } }),
    ];
    for (const respondProviders of cases) {
      const oidcFallback = [{ id: 'oidc', name: '统一认证', type: 'oidc', login_url: '/api/v1/auth/oidc/sso/login' }];
      useSession.setState({
        status: 'loading',
        me: null,
        info: null,
        infoStatus: 'idle',
        infoError: null,
        providers: [{ id: 'local', name: '账号密码', type: 'local', login_url: '/api/v1/auth/login' }],
        error: null,
      });
      globalThis.fetch = async (input) => {
        const url = new URL(String(input), 'http://127.0.0.1');
        if (url.pathname === '/api/v1/system/info') return jsonResponse({ ...sampleInfo, auth: { providers: oidcFallback } });
        if (url.pathname === '/api/v1/auth/providers') return respondProviders();
        return jsonResponse({ error: { code: 'err', message: 'me down' } }, 500);
      };

      await useSession.getState().bootstrap();

      const state = useSession.getState();
      assert.equal(state.status, 'error');
      assert.equal(state.error, '登录方式列表格式异常');
      assert.deepEqual(state.providers, oidcFallback);
    }
  });

  it('订阅者在 commit 或 refreshInfo 同步触发新请求时，旧响应不写入 default_theme', async () => {
    let resolveNewRefresh;
    let triggered = false;
    let infoCalls = 0;
    const unsubscribe = useSession.subscribe((state) => {
      if (!triggered && state.infoStatus === 'ready') {
        triggered = true;
        resolveNewRefresh = useSession.getState().refreshInfo();
      }
    });
    try {
      globalThis.fetch = async (input) => {
        const url = new URL(String(input), 'http://127.0.0.1');
        if (url.pathname === '/api/v1/system/info') {
          infoCalls += 1;
          if (infoCalls === 1) {
            return jsonResponse({
              ...sampleInfo,
              branding: { ...sampleInfo.branding, default_theme: 'dark' },
            });
          }
          return jsonResponse({ error: { code: 'unavailable', message: '刷新失败' } }, 503);
        }
        if (url.pathname === '/api/v1/auth/providers') return jsonResponse({ items: [], total: 0 });
        return jsonResponse(sampleMe);
      };

      await useSession.getState().bootstrap();
      assert.ok(resolveNewRefresh, '订阅者应同步发起新的 refreshInfo');
      await assert.rejects(() => resolveNewRefresh);

      assert.equal(useSession.getState().infoStatus, 'error');
      assert.equal(usePreferences.getState().themeMode, 'system');
    } finally {
      unsubscribe();
    }
  });

  it('useBrandingDraft 状态归并：覆盖保存抢占、恢复默认刷新失败与部分失败重试保留明细', () => {
    // 场景 A：保存写入成功但 refreshInfo 被并发抢占为 error/loading（result.ok && !readyAfter）
    const savePreempted = resolveBrandingBatchState(
      'save',
      {
        ok: true,
        blocked: false,
        succeeded: ['name'],
        failed: null,
        pending: [],
        refreshFailed: false,
        error: null,
      },
      true,
      false,
      '刷新失败',
    );
    assert.equal(savePreempted.hasLocalEdits, false);
    assert.equal(savePreempted.refreshOnlyError, true);
    assert.equal(savePreempted.partialError, false);
    assert.equal(savePreempted.syncDraft, false);
    assert.equal(savePreempted.notifySuccess, false);
    assert.match(savePreempted.error, /已提交保存（平台名称）/);

    // 场景 B：有本地编辑时恢复默认全部成功但刷新失败，清零 hasLocalEdits 避免外部恢复后死提示
    const resetRefreshFailed = resolveBrandingBatchState(
      'reset',
      {
        ok: false,
        blocked: false,
        succeeded: ['name'],
        failed: null,
        pending: [],
        refreshFailed: true,
        error: '已提交恢复默认（平台名称），但重新读取配置失败：503。请点击「重试」确认当前配置。',
      },
      true,
      false,
      '503',
    );
    assert.equal(resetRefreshFailed.hasLocalEdits, false);
    assert.equal(resetRefreshFailed.refreshOnlyError, true);
    assert.equal(resetRefreshFailed.partialError, false);

    // 外部恢复 ready 后 retry 状态机应允许同步并清错
    const retryAfterRefreshOnly = resolveBrandingRetryState(resetRefreshFailed, true);
    assert.equal(retryAfterRefreshOnly.syncDraft, true);
    assert.equal(retryAfterRefreshOnly.clearError, true);

    // 场景 C：部分恢复默认失败且刷新失败，重试成功后保留失败明细
    const resetPartialAndRefreshFailed = resolveBrandingBatchState(
      'reset',
      {
        ok: false,
        blocked: false,
        succeeded: ['name'],
        failed: 'subtitle',
        pending: ['footer'],
        refreshFailed: true,
        error: '恢复默认「副标题」失败：500。',
      },
      false,
      false,
      '503',
    );
    assert.equal(resetPartialAndRefreshFailed.partialError, true);
    assert.equal(resetPartialAndRefreshFailed.refreshOnlyError, false);
    const retryAfterPartial = resolveBrandingRetryState(resetPartialAndRefreshFailed, true);
    assert.equal(retryAfterPartial.syncDraft, false);
    assert.equal(retryAfterPartial.clearError, false);

    // 场景 D：部分保存失败时保留本地编辑与明细
    const savePartialFailed = resolveBrandingBatchState(
      'save',
      {
        ok: false,
        blocked: false,
        succeeded: ['name'],
        failed: 'subtitle',
        pending: ['footer'],
        refreshFailed: false,
        error: '保存「副标题」失败：500。',
      },
      true,
      true,
      null,
    );
    assert.equal(savePartialFailed.hasLocalEdits, true);
    assert.equal(savePartialFailed.partialError, true);
    assert.equal(savePartialFailed.notifySuccess, false);
  });
});
