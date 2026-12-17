import { startTransition, useEffect, useState } from 'react';
import { useLocation, useNavigate } from 'react-router-dom';
import { Alert, Button, Divider, Dropdown, Form, Input, Typography } from 'antd';
import { ApiOutlined, BranchesOutlined, GlobalOutlined, SafetyCertificateOutlined } from '@ant-design/icons';
import { useTranslation } from 'react-i18next';
import { authApi } from '@/api';
import type { NormalizedError } from '@/api';
import { useAuthStore } from '@/stores/auth';
import { clearSessionCache } from '@/queryClient';
import { LOCALES, useLocaleStore } from '@/stores/locale';
import { useThemeStore } from '@/stores/theme';
import { useSiteStore } from '@/stores/site';
import BrandMark from '@/components/BrandMark';

// Coding clients verified against the gateway's protocol fixtures (see docs/api.md).
const CLIENTS = ['Claude Code', 'Codex', 'Gemini CLI', 'OpenCode', 'Cline', 'Roo Code', 'Cursor'];
import { homeFor } from '@/layouts/guards';

export default function Login() {
  const { t } = useTranslation(['auth', 'common']);
  const navigate = useNavigate();
  const location = useLocation();
  const setAuth = useAuthStore((s) => s.setAuth);
  const setLocale = useLocaleStore((s) => s.setLocale);
  const locale = useLocaleStore((s) => s.locale);
  const dark = useThemeStore((s) => s.mode) === 'dark';
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const [needTOTP, setNeedTOTP] = useState(false);
  const [pendingMfaToken, setPendingMfaToken] = useState<string | null>(null);
  const [mode, setMode] = useState<'login' | 'register'>('login');
  const publicMode = useSiteStore((s) => s.publicMode);
  const siteName = useSiteStore((s) => s.name);
  const baseUrl = useSiteStore((s) => s.baseUrl);
  const allowRegistration = useSiteStore((s) => s.allowRegistration);
  const requireInviteCode = useSiteStore((s) => s.requireInviteCode);
  const oauthEnabled = useSiteStore((s) => s.oauthEnabled);
  const oauthProviderName = useSiteStore((s) => s.oauthProviderName);

  useEffect(() => {
    void useSiteStore.getState().refresh();
    // Handle OAuth2/OIDC callback token passed safely in URL hash fragment.
    const hash = window.location.hash;
    if (hash.startsWith('#oauth_token=')) {
      const tok = decodeURIComponent(hash.slice('#oauth_token='.length));
      window.history.replaceState(null, '', '/login');
      if (tok) {
        setLoading(true);
        authApi
          .me(tok)
          .then((user) => {
            clearSessionCache();
            startTransition(() => {
              setAuth(tok, user);
              navigate(homeFor(user.role), { replace: true });
            });
          })
          .catch(() => {
            setError(t('common:loginExt.oauthFailed'));
          })
          .finally(() => setLoading(false));
      }
    } else if (hash.startsWith('#mfa_token=')) {
      const mfaTok = decodeURIComponent(hash.slice('#mfa_token='.length));
      window.history.replaceState(null, '', '/login');
      if (mfaTok) {
        setPendingMfaToken(mfaTok);
      }
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const finishAuth = (token: string, user: Awaited<ReturnType<typeof authApi.login>>['user']) => {
    clearSessionCache();
    const from = (location.state as { from?: string } | null)?.from;
    const isAdm = user.role === 'admin' || user.role === 'readonly_admin';
    const safeFrom =
      typeof from === 'string' &&
      from.startsWith('/') &&
      !from.startsWith('//') &&
      from !== '/login' &&
      (isAdm || !from.startsWith('/admin'))
        ? from
        : null;
    startTransition(() => {
      setAuth(token, user);
      if (user.must_change_password) navigate('/change-password', { replace: true });
      else navigate(safeFrom ?? homeFor(user.role), { replace: true });
    });
  };

  const onFinish = async (values: { username: string; password: string; totp_code?: string; email?: string; invite_code?: string }) => {
    setLoading(true);
    setError(null);
    try {
      if (pendingMfaToken) {
        const res = await authApi.oauthVerifyMFA(pendingMfaToken, (values.totp_code ?? '').trim());
        setPendingMfaToken(null);
        finishAuth(res.token, res.user);
        return;
      }
      if (mode === 'register') {
        const res = await authApi.register({
          username: values.username.trim(),
          email: values.email?.trim(),
          password: values.password,
          invite_code: values.invite_code?.trim(),
        });
        finishAuth(res.token, res.user);
        return;
      }
      const res = await authApi.login(values.username.trim(), values.password, values.totp_code?.trim());
      finishAuth(res.token, res.user);
    } catch (e) {
      const err = e as NormalizedError;
      if (err.code === 'totp_required') {
        setNeedTOTP(true);
        setError(t('common:loginExt.mfaRequired'));
      } else if (err.status === 423) setError(t('auth:login.locked'));
      else if (err.status === 401) setError(err.message || t('auth:login.failed'));
      else if (err.status === 403) setError(err.message || t('auth:login.disabled'));
      else setError(err.message || t('common:error.network'));
    } finally {
      setLoading(false);
    }
  };

  return (
    <div className="yz-login">
      {/* ---------- left: brand panel ---------- */}
      <aside className="yz-login-hero">
        <div className="yz-login-hero-inner">
          <div className="yz-login-logo">
            <BrandMark size={24} color="#fafafa" stroke="#18181b" />
            <span className="yz-login-logo-name">{siteName}</span>
          </div>

          <div className="yz-login-hero-body">
            <h1 className="yz-login-headline">{t(publicMode ? 'common:portal.headline' : 'auth:login.headline')}</h1>
            <p className="yz-login-desc">{t(publicMode ? 'common:portal.description' : 'auth:login.description')}</p>

            <div className="yz-login-code" aria-hidden>
              <div className="yz-login-code-bar">
                <span>curl</span>
                <span className="yz-login-code-path">POST /v1/chat/completions</span>
              </div>
              <pre>
                <span className="c-cmd">curl</span> {baseUrl}/chat/completions \{'\n'}
                {'  '}<span className="c-flag">-H</span> <span className="c-str">"Authorization: Bearer sk-your-key"</span> \{'\n'}
                {'  '}<span className="c-flag">-d</span> <span className="c-str">{`'{"model": "${publicMode ? '<MODEL>' : 'yz-auto'}",`}</span>{'\n'}
                {'       '}<span className="c-str">{`"messages": [{"role": "user", "content": "你好"}]}'`}</span>
              </pre>
            </div>

            <div className="yz-login-clients">
              <span className="yz-login-clients-label">{t('auth:login.clientsLabel')}</span>
              {CLIENTS.map((c) => (
                <span key={c} className="yz-login-client">
                  {c}
                </span>
              ))}
              <span className="yz-login-clients-note">{t('auth:login.clientsNote')}</span>
            </div>

            <ul className="yz-login-points">
              <li>
                <ApiOutlined />
                <div>
                  <b>{t('auth:login.point1Title')}</b>
                  <span>{t(publicMode ? 'common:portal.point1Desc' : 'auth:login.point1Desc')}</span>
                </div>
              </li>
              <li>
                <BranchesOutlined />
                <div>
                  <b>{t(publicMode ? 'common:portal.point2Title' : 'auth:login.point2Title')}</b>
                  <span>{t(publicMode ? 'common:portal.point2Desc' : 'auth:login.point2Desc')}</span>
                </div>
              </li>
              <li>
                <SafetyCertificateOutlined />
                <div>
                  <b>{t(publicMode ? 'common:portal.point3Title' : 'auth:login.point3Title')}</b>
                  <span>{t(publicMode ? 'common:portal.point3Desc' : 'auth:login.point3Desc')}</span>
                </div>
              </li>
            </ul>

            {!publicMode && <div className="yz-login-facts">
              <div>
                <b>29</b>
                <span>{t('auth:login.factProviders')}</span>
              </div>
              <div>
                <b>6</b>
                <span>{t('auth:login.factEndpoints')}</span>
              </div>
              <div>
                <b>3</b>
                <span>{t('auth:login.factProtocols')}</span>
              </div>
              <div>
                <b>&lt; 3 ms</b>
                <span>{t('auth:login.factLatency')}</span>
              </div>
            </div>}
          </div>

          <div className="yz-login-hero-foot">{t(publicMode ? 'common:portal.footer' : 'auth:login.footer')}</div>
        </div>
      </aside>

      {/* ---------- right: form panel ---------- */}
      <main className="yz-login-panel">
        <div className="yz-login-panel-top">
          <Dropdown
            menu={{ items: LOCALES.map((l) => ({ key: l.key, label: l.label, onClick: () => setLocale(l.key) })) }}
            placement="bottomRight"
          >
            <Button type="text" size="small" icon={<GlobalOutlined />} style={{ color: 'var(--yz-text-secondary)' }}>
              {LOCALES.find((l) => l.key === locale)?.label}
            </Button>
          </Dropdown>
        </div>

        <div className="yz-login-form">
          <div className="yz-login-form-mobile-brand">
            <BrandMark size={22} color={dark ? '#fafafa' : '#18181b'} stroke={dark ? '#18181b' : '#ffffff'} />
            <span>{siteName}</span>
          </div>
          <h2 className="yz-login-title">{t(mode === 'register' ? 'common:loginExt.registerSubmit' : 'auth:login.title')}</h2>
          <p className="yz-login-subtitle">{publicMode ? siteName : t('auth:login.subtitle')}</p>

          {error ? <Alert type="error" showIcon message={error} style={{ marginBottom: 16 }} /> : null}

          <Form layout="vertical" onFinish={onFinish} requiredMark={false} autoComplete="off">
            {pendingMfaToken ? (
              <>
                <Alert type="info" showIcon message={t('common:loginExt.mfaPendingHint')} style={{ marginBottom: 16 }} />
                <Form.Item
                  name="totp_code"
                  label={t('common:loginExt.mfaCodeLabel')}
                  rules={[{ required: true, message: t('common:loginExt.mfaCodeRequired') }]}
                >
                  <Input placeholder={t('common:loginExt.mfaCodePlaceholder')} maxLength={6} autoFocus />
                </Form.Item>
                <Button type="primary" htmlType="submit" block loading={loading} style={{ marginTop: 4, height: 36 }}>
                  {t('common:loginExt.mfaVerifySubmit')}
                </Button>
                <div style={{ textAlign: 'center', marginTop: 12 }}>
                  <Button type="link" size="small" onClick={() => { setPendingMfaToken(null); setError(null); }}>
                    {t('common:loginExt.backToLogin')}
                  </Button>
                </div>
              </>
            ) : (
              <>
                <Form.Item
                  name="username"
                  label={t('auth:login.username')}
                  rules={[{ required: true, message: t('common:common.required') }]}
                >
                  <Input placeholder={t('auth:login.usernamePlaceholder')} autoFocus />
                </Form.Item>
                <Form.Item
                  name="password"
                  label={t('auth:login.password')}
                  rules={[{ required: true, message: t('common:common.required') }]}
                >
                  <Input.Password placeholder={t('auth:login.passwordPlaceholder')} />
                </Form.Item>
                {mode === 'register' ? (
                  <>
                    <Form.Item name="email" label={t('common:loginExt.emailOptional')}>
                      <Input placeholder="you@example.com" />
                    </Form.Item>
                    {requireInviteCode ? (
                      <Form.Item
                        name="invite_code"
                        label={t('common:loginExt.inviteCode')}
                        rules={[{ required: true, message: t('common:loginExt.inviteCodeRequired') }]}
                      >
                        <Input placeholder="INV-XXXXXXXX" />
                      </Form.Item>
                    ) : null}
                  </>
                ) : null}
                {mode === 'login' && needTOTP ? (
                  <Form.Item
                    name="totp_code"
                    label={t('common:loginExt.mfaCodeLabel')}
                    rules={[{ required: true, message: t('common:loginExt.mfaCodeRequired') }]}
                  >
                    <Input placeholder={t('common:loginExt.mfaCodePlaceholder')} maxLength={6} autoFocus />
                  </Form.Item>
                ) : null}
                <Button type="primary" htmlType="submit" block loading={loading} style={{ marginTop: 4, height: 36 }}>
                  {mode === 'register' ? t('common:loginExt.registerSubmit') : t('auth:login.submit')}
                </Button>
              </>
            )}
          </Form>

          {!pendingMfaToken && oauthEnabled ? (
            <>
              <Divider plain style={{ margin: '16px 0' }}>
                {t('common:loginExt.or')}
              </Divider>
              <Button block style={{ height: 36 }} onClick={() => { window.location.href = '/api/auth/oauth/start'; }}>
                {t('common:loginExt.ssoButton', { provider: oauthProviderName || 'SSO' })}
              </Button>
            </>
          ) : null}

          {!pendingMfaToken && allowRegistration ? (
            <div style={{ textAlign: 'center', marginTop: 12 }}>
              <Button
                type="link"
                size="small"
                onClick={() => {
                  setMode(mode === 'login' ? 'register' : 'login');
                  setError(null);
                  setNeedTOTP(false);
                }}
              >
                {mode === 'login' ? t('common:loginExt.noAccount') : t('common:loginExt.hasAccount')}
              </Button>
            </div>
          ) : null}

          <Typography.Text type="secondary" className="yz-login-hint">
            {t(allowRegistration ? requireInviteCode ? 'common:portal.invite' : 'common:portal.signup' :
              oauthEnabled ? 'common:portal.sso' : 'auth:login.hint')}
          </Typography.Text>
        </div>

        <div className="yz-login-panel-foot">
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            {t(publicMode ? 'common:portal.footer' : 'auth:login.footer')}
          </Typography.Text>
        </div>
      </main>
    </div>
  );
}
