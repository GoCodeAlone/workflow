import { describe, expect, it, vi } from 'vitest';
import { fireEvent, render, screen } from '@testing-library/react';
import ExecutionDetail from './ExecutionDetail.tsx';

const payload = {
  'key <em>literal</em>': '<img data-marker=literal src=about:blank><script>literal</script>',
  escaped: 'quote " and &amp; <key>literal</key>',
  total: 12.5,
  nested: { active: true, empty: null },
};
const raw = '<b data-marker=literal>plain</b>\n<str>literal</str>';

vi.mock('../../store/observabilityStore.ts', () => ({
  default: () => ({
    selectedExecution: {
      id: 'execution', workflow_id: 'workflow', trigger_type: 'http',
      status: 'completed', started_at: '2026-01-01T00:00:00Z',
      trigger_data: payload, output_data: raw,
    },
    executionSteps: [{
      id: 'step', execution_id: 'execution', step_name: 'test step',
      step_type: 'test', status: 'completed', sequence_num: 1,
      input_data: payload, output_data: raw,
    }],
    fetchExecutionSteps: vi.fn(),
  }),
}));

describe('ExecutionDetail JSON display', () => {
  function assertLiteral(pre: HTMLPreElement, expected: string) {
    expect(pre.querySelector('img, script, b, em, [data-marker]')).toBeNull();
    expect(pre.textContent).toBe(expected);
    expect([...pre.querySelectorAll('*')].every((el) => el.tagName === 'SPAN')).toBe(true);
  }

  it('shows stored trigger and output data literally, without interpreting markup', () => {
    const { container } = render(<ExecutionDetail />);
    fireEvent.click(screen.getByRole('button', { name: 'input' }));
    expect(container.querySelector('pre')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: /Trigger Data/ }));
    const pre = container.querySelector('pre')!;
    assertLiteral(pre, JSON.stringify(payload, null, 2));
    expect([...pre.querySelectorAll('span')].find((el) => el.textContent === '"total"')).toHaveStyle({ color: '#89b4fa' });
    expect([...pre.querySelectorAll('span')].find((el) => el.textContent === '12.5')).toHaveStyle({ color: '#fab387' });
    expect([...pre.querySelectorAll('span')].find((el) => el.textContent === JSON.stringify(payload.escaped))).toHaveStyle({ color: '#a6e3a1' });
    fireEvent.click(screen.getByRole('button', { name: 'output' }));
    fireEvent.click(screen.getByRole('button', { name: /Output Data/ }));
    assertLiteral(container.querySelector('pre')!, raw);
  });

  it('shows stored step input and output data literally', () => {
    const { container } = render(<ExecutionDetail />);
    fireEvent.click(screen.getByText('test step'));
    fireEvent.click(screen.getByRole('button', { name: /Input Data/ }));
    fireEvent.click(screen.getByRole('button', { name: /Output Data/ }));
    const views = container.querySelectorAll('pre');
    expect(views).toHaveLength(2);
    assertLiteral(views[0], JSON.stringify(payload, null, 2));
    assertLiteral(views[1], raw);
  });
});
