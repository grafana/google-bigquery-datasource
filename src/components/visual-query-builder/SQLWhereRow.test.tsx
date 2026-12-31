import React, { useState } from 'react';

import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';

import type { SQLExpression } from '../../types';

import type { Config } from './AwesomeQueryBuilder';
import { SQLWhereRow } from './SQLWhereRow';

const config: Partial<Config> = {
  fields: { price: { type: 'number', valueSources: ['value'] } },
};

const priceFilter = (value: number): SQLExpression => ({
  whereJsonTree: {
    id: 'root',
    type: 'group',
    children1: [
      {
        id: 'rule',
        type: 'rule',
        properties: {
          field: 'price',
          operator: 'greater',
          value: [value],
          valueSrc: ['value'],
          valueType: ['number'],
        },
      },
    ],
  },
});

const setup = async (value: number) => {
  const onSqlChange = jest.fn();
  const Wrapper = () => {
    const [sql, setSql] = useState(priceFilter(value));
    return (
      <SQLWhereRow
        sql={sql}
        config={config}
        onSqlChange={(next) => {
          onSqlChange(next);
          setSql(next);
        }}
      />
    );
  };
  render(<Wrapper />);
  return { input: await screen.findByRole('spinbutton'), onSqlChange };
};

describe('SQLWhereRow number filter', () => {
  beforeAll(() => {
    // Combobox measures its text on a canvas, which jsdom does not implement.
    jest
      .spyOn(HTMLCanvasElement.prototype, 'getContext')
      .mockReturnValue({ measureText: () => ({ width: 10 }) } as unknown as RenderingContext);
  });

  afterAll(() => {
    jest.restoreAllMocks();
  });

  it.each(['0.5', '-1.25', '10'])('keeps %s as it is typed', async (typed) => {
    const { input, onSqlChange } = await setup(7);

    await userEvent.clear(input);
    await userEvent.type(input, typed);

    expect(input).toHaveValue(Number(typed));
    expect(onSqlChange).toHaveBeenLastCalledWith(expect.objectContaining({ whereString: `price > ${typed}` }));
  });

  it('keeps the row when the value is cleared', async () => {
    const { input } = await setup(7);

    await userEvent.clear(input);

    expect(screen.getByRole('spinbutton')).toHaveValue(null);
    expect(screen.getByText('price')).toBeInTheDocument();
  });
});
