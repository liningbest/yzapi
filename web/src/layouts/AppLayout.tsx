import { Suspense, useEffect, useMemo, useState } from 'react';
import { Outlet, useLocation, useNavigate } from 'react-router-dom';
import { Breadcrumb, Button, Drawer, Dropdown, Layout, Menu, Spin, Tag, Tooltip, Typography, message } from 'antd';
import type { MenuProps } from 'antd';
import {
  GlobalOutlined,
  InfoCircleOutlined,
  KeyOutlined,
  LogoutOutlined,
  MenuFoldOutlined,
  MenuUnfoldOutlined,
  MoonOutlined,
  SafetyCertificateOutlined,
  SunOutlined,
  SwapOutlined,
  UserOutlined,
} from '@ant-design/icons';
import { useQuery } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { BalanceLink } from '@/pages/console/BalanceControls';
import { useSiteName, useSiteStore } from '@/stores/site';
import { authApi } from '@/api';
import { useAuthStore, isAdmin, isWriteAdmin } from '@/stores/auth';
import { clearSessionCache } from '@/queryClient';
import { useThemeStore } from '@/stores/theme';
import { LOCALES, useLocaleStore } from '@/stores/locale';
import { useIsCompact, useIsMobile } from '@/hooks/useMediaQuery';
import BrandMark from '@/components/BrandMark';
import AboutModal from '@/components/AboutModal';
import MfaModal from '@/components/MfaModal';
import { ADMIN_NAV, CONSOLE_NAV, findNav, type NavItem } from './routes';

const { Sider, Header, Content } = Layout;

interface Props {
  area: 'admin' | 'console';
}

export default function AppLayout({ area }: Props) {
  const { t } = useTranslation();
  const siteName = useSiteName();
  const navigate = useNavigate();
  const location = useLocation();
  const user = useAuthStore((s) => s.user);
  const setUser = useAuthStore((s) => s.setUser);
  const clearAuth = useAuthStore((s) => s.clear);
  const themeMode = useThemeStore((s) => s.mode);
  const toggleTheme = useThemeStore((s) => s.toggle);
  const locale = useLocaleStore((s) => s.locale);
  const setLocale = useLocaleStore((s) => s.setLocale);
  const mobile = useIsMobile();
  const compact = useIsCompact();
  const [collapsed, setCollapsed] = useState(false);
  const [mobileOpen, setMobileOpen] = useState(false);
  const [aboutOpen, setAboutOpen] = useState(false);
  const [mfaOpen, setMfaOpen] = useState(false);

  // auto-collapse under 1200px
  useEffect(() => setCollapsed(compact), [compact]);
  useEffect(() => setMobileOpen(false), [location.pathname]);

  // keep user fresh (also validates the token)
  const me = useQuery({ queryKey: ['auth', 'me'], queryFn: () => authApi.me(), staleTime: 60_000 });
  useEffect(() => {
    if (me.data) setUser(me.data);
  }, [me.data, setUser]);

  const publicMode = useSiteStore(s => s.publicMode);
  const balanceEnabled = useSiteStore(s => s.balanceEnabled);
  const nav = useMemo(() => area === 'admin' ? ADMIN_NAV : CONSOLE_NAV
    .filter(n => n.navKey !== 'balance' || balanceEnabled)
    .map(n => n.navKey === 'myGroup' && publicMode ? { ...n, navKey: 'quota' } : n),
    [area, balanceEnabled, publicMode]);
  const current = nav.find(n => n.path === location.pathname) ?? findNav(location.pathname);

  const menuItems = useMemo<MenuProps['items']>(() => {
    const groups = new Map<string, NavItem[]>();
    nav.forEach((n) => {
      const g = n.group ?? '';
      groups.set(g, [...(groups.get(g) ?? []), n]);
    });
    const items: MenuProps['items'] = [];
    groups.forEach((list, g) => {
      const children = list.map((n) => {
        const Icon = n.icon;
        return { key: n.path, icon: <Icon />, label: t(`nav.${n.navKey}`) };
      });
      if (g && !collapsed) {
        items.push({ type: 'group', key: `g-${g}`, label: t(`nav.${g}`), children });
      } else {
        items.push(...children);
      }
    });
    return items;
  }, [nav, t, collapsed]);

  const onLogout = async () => {
    try {
      await authApi.logout();
    } catch {
      /* ignore */
    }
    clearAuth();
    clearSessionCache();
    message.success(t('header.logoutSuccess'));
    navigate('/login', { replace: true });
  };

  const userMenu: MenuProps['items'] = [
    ...(isAdmin(user)
      ? [
          {
            key: 'switch',
            icon: <SwapOutlined />,
            label: area === 'admin' ? t('header.toConsole') : t('header.toAdmin'),
            onClick: () => navigate(area === 'admin' ? '/console/models' : '/admin/overview'),
          },
          { type: 'divider' as const },
        ]
      : []),
    { key: 'pwd', icon: <KeyOutlined />, label: t('header.changePassword'), onClick: () => navigate('/change-password') },
    { key: 'mfa', icon: <SafetyCertificateOutlined />, label: t('mfa.menuLabel'), onClick: () => setMfaOpen(true) },
    { key: 'about', icon: <InfoCircleOutlined />, label: t('header.about'), onClick: () => setAboutOpen(true) },
    { type: 'divider' as const },
    { key: 'logout', icon: <LogoutOutlined />, label: t('header.logout'), danger: true, onClick: onLogout },
  ];

  const langMenu: MenuProps['items'] = LOCALES.map((l) => ({
    key: l.key,
    label: l.label,
    onClick: () => setLocale(l.key),
  }));

  const siderInner = (isCollapsed: boolean) => (
    <>
      <div
        className={`yz-sider-logo${isCollapsed ? ' collapsed' : ''}`}
        onClick={() => navigate(area === 'admin' ? '/admin/overview' : '/console/models')}
        style={{ cursor: 'pointer' }}
      >
        <BrandMark size={24} color={themeMode === 'dark' ? '#fafafa' : '#18181b'} stroke={themeMode === 'dark' ? '#18181b' : '#ffffff'} />
        {!isCollapsed ? (
          <div style={{ minWidth: 0 }}>
            <div className="brand-name">{siteName}</div>
            <div className="brand-sub">{area === 'admin' ? t('app.adminConsole') : t('app.userConsole')}</div>
          </div>
        ) : null}
      </div>
      <Menu
        className="yz-sider-menu"
        theme="light"
        mode="inline"
        inlineCollapsed={isCollapsed}
        selectedKeys={current ? [current.path] : []}
        items={menuItems}
        onClick={({ key }) => navigate(key)}
      />
      <div className="yz-sider-footer">
        <span className="yz-avatar" style={{ width: 24, height: 24 }}>
          {user?.username?.slice(0, 1).toUpperCase() || <UserOutlined />}
        </span>
        {!isCollapsed ? (
          <div style={{ minWidth: 0 }}>
            <div className="name">{user?.username}</div>
            <div className="role">{t(`role.${user?.role ?? 'user'}`)}</div>
          </div>
        ) : null}
      </div>
    </>
  );

  return (
    <Layout className="yz-layout" hasSider={!mobile}>
      {mobile ? (
        <Drawer
          placement="left"
          open={mobileOpen}
          onClose={() => setMobileOpen(false)}
          width={220}
          closable={false}
          styles={{ body: { padding: 0, background: 'var(--yz-sider)', display: 'flex', flexDirection: 'column' } }}
        >
          {siderInner(false)}
        </Drawer>
      ) : (
        <Sider className="yz-sider" width={220} collapsedWidth={56} collapsed={collapsed} trigger={null} collapsible>
          {siderInner(collapsed)}
        </Sider>
      )}
      <Layout>
        <Header className="yz-header">
          <div className="yz-header-left">
            <Tooltip title={collapsed ? t('header.expand') : t('header.collapse')}>
              <Button
                type="text"
                className="yz-header-btn"
                icon={mobile ? <MenuUnfoldOutlined /> : collapsed ? <MenuUnfoldOutlined /> : <MenuFoldOutlined />}
                onClick={() => (mobile ? setMobileOpen(true) : setCollapsed((c) => !c))}
              />
            </Tooltip>
            {mobile ? (
              <div className="yz-header-title">{current ? t(`nav.${current.navKey}`) : siteName}</div>
            ) : (
              <Breadcrumb
                className="yz-header-crumb"
                items={[
                  { title: area === 'admin' ? t('app.adminConsole') : t('app.userConsole') },
                  ...(current ? [{ title: <span className="yz-header-current">{t(`nav.${current.navKey}`)}</span> }] : []),
                ]}
              />
            )}
          </div>
          <div className="yz-header-right">
            {area === 'console' && balanceEnabled && <BalanceLink mobile={mobile} />}
            {area === 'admin' && user && !isWriteAdmin(user) ? (
              <Tag color="gold" style={{ marginRight: 4 }}>
                {t('adminExt.readOnlyBadge')}
              </Tag>
            ) : null}
            <Dropdown menu={{ items: langMenu, selectedKeys: [locale] }} placement="bottomRight">
              <Button type="text" className="yz-header-btn" icon={<GlobalOutlined />} aria-label={t('header.language')} />
            </Dropdown>
            <Tooltip title={themeMode === 'dark' ? t('header.light') : t('header.dark')}>
              <Button
                type="text"
                className="yz-header-btn"
                icon={themeMode === 'dark' ? <SunOutlined /> : <MoonOutlined />}
                onClick={toggleTheme}
              />
            </Tooltip>
            <Tooltip title={t('header.about')}>
              <Button type="text" className="yz-header-btn" icon={<InfoCircleOutlined />} onClick={() => setAboutOpen(true)} />
            </Tooltip>
            <Dropdown menu={{ items: userMenu }} placement="bottomRight" trigger={['click']}>
              <div className="yz-user-chip">
                <span className="yz-avatar" style={{ width: 20, height: 20 }}>
                  {user?.username?.slice(0, 1).toUpperCase()}
                </span>
                {!mobile ? (
                  <Typography.Text style={{ maxWidth: 140, fontSize: 13, fontWeight: 500 }} ellipsis>
                    {user?.username}
                  </Typography.Text>
                ) : null}
              </div>
            </Dropdown>
          </div>
        </Header>
        <Content>
          <div className="yz-content">
            <Suspense
              fallback={
                <div style={{ display: 'flex', justifyContent: 'center', padding: 80 }}>
                  <Spin size="large" />
                </div>
              }
            >
              <Outlet />
            </Suspense>
          </div>
        </Content>
      </Layout>
      <AboutModal open={aboutOpen} onClose={() => setAboutOpen(false)} />
      <MfaModal open={mfaOpen} onClose={() => setMfaOpen(false)} />
    </Layout>
  );
}
