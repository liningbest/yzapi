import { Col, Divider, Form, Input, InputNumber, Row, Switch, Typography } from 'antd';
import { useTranslation } from 'react-i18next';
import { settingsApi } from '@/api';
import type { PerformanceSettings } from '@/types';
import { SaveBar, useSaveSettings, useSyncForm } from './shared';

interface Props {
  data?: PerformanceSettings;
}

type Unit = 'seconds' | 'kib' | 'mib' | 'count' | 'times' | 'ms';

interface FieldDef {
  name: keyof PerformanceSettings;
  min: number;
  max?: number;
  unit: Unit;
}

const FIELDS: FieldDef[] = [
  { name: 'max_concurrency', min: 0, unit: 'count' },
  { name: 'queue_size', min: 0, unit: 'count' },
  { name: 'queue_timeout_sec', min: 1, max: 3600, unit: 'seconds' },
  { name: 'request_timeout_sec', min: 1, max: 3600, unit: 'seconds' },
  { name: 'stream_idle_timeout_sec', min: 1, max: 3600, unit: 'seconds' },
  { name: 'max_body_kb', min: 1, unit: 'kib' },
  { name: 'native_body_kb', min: 0, max: 131072, unit: 'kib' },
  { name: 'cooldown_sec', min: 0, max: 86400, unit: 'seconds' },
  { name: 'max_retries', min: 0, max: 20, unit: 'times' },
  { name: 'upstream_connect_timeout_sec', min: 1, max: 300, unit: 'seconds' },
  { name: 'max_body_memory_mb', min: 0, max: 65536, unit: 'mib' },
  { name: 'vector_max_concurrency', min: 1, max: 1024, unit: 'count' },
  { name: 'vector_timeout_sec', min: 1, max: 300, unit: 'seconds' },
  { name: 'max_inflight_async_tasks_per_user', min: 0, max: 100000, unit: 'count' },
];

export default function PerformanceTab({ data }: Props) {
  const { t } = useTranslation(['settings', 'common']);
  const [form] = Form.useForm<PerformanceSettings>();
  useSyncForm(form, data);
  const save = useSaveSettings((body: PerformanceSettings) => settingsApi.savePerformance(body));

  const unitLabel = (u: Unit) => {
    switch (u) {
      case 'seconds':
        return t('common:common.seconds');
      case 'kib':
        return 'KiB';
      case 'mib':
        return 'MiB';
      case 'ms':
        return 'ms';
      case 'times':
        return t('settings:unit.times');
      default:
        return undefined;
    }
  };

  return (
    <Form<PerformanceSettings>
      form={form}
      layout="vertical"
      initialValues={data}
      onFinish={(values) => save.mutate(values)}
    >
      <Typography.Paragraph type="secondary" style={{ marginBottom: 20 }}>
        {t('settings:performance.intro')}
      </Typography.Paragraph>
      <Row gutter={[24, 0]}>
        {FIELDS.map((f) => (
          <Col xs={24} lg={12} key={f.name}>
            <Form.Item
              name={f.name}
              label={t(`settings:performance.${f.name}.label`)}
              extra={
                f.name === 'max_body_memory_mb'
                  ? `${t(`settings:performance.${f.name}.extra`)} (0 = Auto cgroup/RAM)`
                  : t(`settings:performance.${f.name}.extra`)
              }
              rules={[{ required: true, message: t('common:common.required') }]}
            >
              <InputNumber
                min={f.min}
                max={f.max}
                precision={0}
                style={{ width: '100%' }}
                addonAfter={unitLabel(f.unit)}
              />
            </Form.Item>
          </Col>
        ))}
      </Row>
      <Divider orientation="left" plain>
        Stream Keepalive / Failover / Upstream Compression
      </Divider>
      <Row gutter={[24, 0]}>
        <Col xs={24} lg={8}>
          <Form.Item name="sse_keepalive_sec" label={t('common:adminExt.sseKeepalive')} extra={t('common:adminExt.sseKeepaliveExtra')}>
            <InputNumber min={0} max={300} precision={0} style={{ width: '100%' }} addonAfter={unitLabel('seconds')} />
          </Form.Item>
        </Col>
        <Col xs={24} lg={8}>
          <Form.Item name="retry_backoff_ms" label={t('common:adminExt.retryBackoff')} extra={t('common:adminExt.retryBackoffExtra')}>
            <InputNumber min={0} max={5000} precision={0} style={{ width: '100%' }} addonAfter="ms" />
          </Form.Item>
        </Col>
        <Col xs={24} lg={8}>
          <Form.Item name="disable_upstream_retry" label={t('common:adminExt.disableUpstreamRetry')} valuePropName="checked" extra={t('common:adminExt.disableUpstreamRetryExtra')}>
            <Switch />
          </Form.Item>
        </Col>
        <Col xs={24} lg={8}>
          <Form.Item name="pre_header_keepalive" label={t('common:adminExt.preHeader')} valuePropName="checked" extra={t('common:adminExt.preHeaderExtra')}>
            <Switch />
          </Form.Item>
        </Col>
        <Col xs={24} lg={8}>
          <Form.Item
            name="upstream_gzip_hosts"
            label={t('common:adminExt.gzipHosts')}
            extra={t('common:adminExt.gzipHostsExtra')}
          >
            <Input placeholder="api.openai.com,*.example.com" />
          </Form.Item>
        </Col>
        <Col xs={24} lg={8}>
          <Form.Item name="upstream_gzip_min_kb" label={t('common:adminExt.gzipMinKb')} extra={t('common:adminExt.gzipMinKbExtra')}>
            <InputNumber min={1} max={10240} precision={0} style={{ width: '100%' }} addonAfter="KiB" />
          </Form.Item>
        </Col>
      </Row>
      <SaveBar loading={save.isPending} />
    </Form>
  );
}
