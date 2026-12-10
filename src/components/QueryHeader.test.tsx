import React from 'react';

import { EditorMode } from '@grafana/plugin-ui';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';

import { BigQueryAPI } from '../api';
import { BigQueryDatasource } from '../datasource';
import { QueryWithDefaults } from '../types';

import { QueryHeader } from './QueryHeader';

const copyToClipboard = jest.fn();

jest.mock('@grafana/assistant', () => ({
  QueryWithAssistantButton: () => null,
}));

jest.mock('utils/hooks', () => ({
  ...jest.requireActual('utils/hooks'),
  useCopyToClipboard: () => [{}, copyToClipboard],
}));

const query = {
  refId: 'A',
  editorMode: EditorMode.Code,
  rawSql: 'SELECT 1',
  sql: {},
} as unknown as QueryWithDefaults;

function setup() {
  const onChange = jest.fn();
  render(
    <QueryHeader
      query={query}
      queryRowFilter={{ filter: false, group: false, order: false, preview: false }}
      onChange={onChange}
      onRunQuery={jest.fn()}
      onQueryRowChange={jest.fn()}
      apiClient={{} as BigQueryAPI}
      isQueryRunnable
      datasource={{ instanceSettings: {} } as unknown as BigQueryDatasource}
      queries={[]}
    />
  );
  fireEvent.click(screen.getByLabelText('Builder'));
  return { onChange };
}

describe('QueryHeader', () => {
  beforeEach(() => {
    copyToClipboard.mockClear();
  });

  it('asks for confirmation before switching from code to builder mode', () => {
    const { onChange } = setup();

    expect(screen.getByRole('dialog', { name: 'Warning' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Discard code and switch' })).toHaveFocus();
    expect(onChange).not.toHaveBeenCalled();
  });

  it('copies the code and switches to builder mode', () => {
    const { onChange } = setup();

    fireEvent.click(screen.getByRole('button', { name: 'Copy code and switch' }));

    expect(copyToClipboard).toHaveBeenCalledWith('SELECT 1');
    expect(onChange).toHaveBeenCalledWith(expect.objectContaining({ editorMode: EditorMode.Builder }));
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  });

  it('discards the code and switches to builder mode', async () => {
    const { onChange } = setup();

    fireEvent.click(screen.getByRole('button', { name: 'Discard code and switch' }));

    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(copyToClipboard).not.toHaveBeenCalled();
    expect(onChange).toHaveBeenCalledWith(expect.objectContaining({ editorMode: EditorMode.Builder }));
  });

  it('stays in code mode when canceled', () => {
    const { onChange } = setup();

    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));

    expect(copyToClipboard).not.toHaveBeenCalled();
    expect(onChange).not.toHaveBeenCalled();
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  });
});
